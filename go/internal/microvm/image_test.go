//go:build linux

// Port of the tests of mj-microvm/src/image.rs.

package microvm

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func microvmWriteTestImage(t *testing.T, layout MicrovmLayout, id string, architecture string) {
	t.Helper()
	microvmMustMkdirAll(t, layout.Image(id))
	microvmMustWrite(t, filepath.Join(layout.Image(id), "root.ext4"), []byte("disk"))
	config, err := json.Marshal(MicrovmImageConfig{
		Format:       MicrovmMetadataFormat,
		ID:           id,
		Architecture: architecture,
		Env:          []string{},
		Entrypoint:   []string{},
		Cmd:          []string{},
		Labels:       map[string]string{},
		RootBytes:    4,
	})
	if err != nil {
		t.Fatal(err)
	}
	microvmMustWrite(t, filepath.Join(layout.Image(id), "config.json"), config)
}

func microvmTestHostArchitecture(t *testing.T) string {
	t.Helper()
	host, err := MicrovmHostArchitecture()
	if err != nil {
		t.Fatal(err)
	}
	return host
}

// An engine that predates the architecture check may have cached a
// single-platform image for another architecture; it must not boot.
func TestACachedImageForAnotherArchitectureIsNotReused(t *testing.T) {
	layout := NewMicrovmLayout(t.TempDir())
	if err := layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	other := "amd64"
	if microvmTestHostArchitecture(t) == "amd64" {
		other = "arm64"
	}
	id := strings.Repeat("d", 64)
	microvmWriteTestImage(t, layout, id, other)
	refs := MicrovmImageRefs{Format: MicrovmMetadataFormat, Refs: map[string]string{"foreign:latest": id}}
	if err := refs.Write(layout); err != nil {
		t.Fatal(err)
	}

	_, _, err := MicrovmEnsureImage(layout, "foreign:latest", nil, MicrovmPullPolicyNever)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("is linux/%s, but this Nitro host runs", other)) {
		t.Fatalf("%v", err)
	}
}

func TestMaintainKeepsTheInUseDiskAndRemovesAnUnkeptUnusedReference(t *testing.T) {
	layout := NewMicrovmLayout(t.TempDir())
	if err := layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	live := strings.Repeat("a", 64)
	unused := strings.Repeat("b", 64)
	for _, id := range []string{live, unused} {
		microvmWriteTestImage(t, layout, id, microvmTestHostArchitecture(t))
	}
	refs := MicrovmImageRefs{Format: MicrovmMetadataFormat, Refs: map[string]string{
		"live:latest":   live,
		"unused:latest": unused,
	}}
	if err := refs.Write(layout); err != nil {
		t.Fatal(err)
	}
	microvmMustMkdirAll(t, layout.VM("live"))
	state := MicrovmVmState{
		Format:         MicrovmStateFormat,
		ID:             strings.Repeat("c", 64),
		Name:           "live",
		ImageReference: "live:latest",
		ImageID:        live,
		Labels:         map[string]string{},
		VCPUs:          1,
		NanoCPUs:       1_000_000_000,
		MemoryBytes:    1,
		Env:            []string{},
		Entrypoint:     []string{},
		Cmd:            []string{},
		Volumes:        []MicrovmVmVolume{},
		Slot:           0,
		EngineBuild:    "test",
	}
	if err := state.Write(layout); err != nil {
		t.Fatal(err)
	}

	removed, err := MicrovmImageReconcileReferences(layout, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(removed, []string{"live:latest", "unused:latest"}) {
		t.Fatalf("removed %q", removed)
	}
	pruned, err := MicrovmImagePrune(layout)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pruned, unused) || slices.Contains(pruned, live) {
		t.Fatalf("pruned %q", pruned)
	}
	if !microvmExists(layout.Image(live)) || microvmExists(layout.Image(unused)) {
		t.Fatal("prune removed the in-use image or kept the unused one")
	}
	after, err := MicrovmImageRefsRead(layout)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Refs) != 0 {
		t.Fatalf("refs left: %v", after.Refs)
	}
}

// Docker and Podman skip an image entrypoint of exactly one empty word and no
// other. An image that an older engine stored on this host must follow the
// same rule, because it is not pulled again.
func TestAStoredImageStartsWithTheEntrypointThatDockerAndPodmanWouldRun(t *testing.T) {
	const notFound = "not found in $PATH"
	shell := []string{"sh", "-c", "exit 0"}
	for index, testCase := range []struct {
		entrypoint, cmd, command []string
		// refusal is part of the error, or empty when the VM's command starts.
		refusal string
	}{
		{entrypoint: []string{""}, command: shell},
		{entrypoint: []string{""}, cmd: shell},
		{entrypoint: []string{""}, refusal: "the image has no command"},
		{entrypoint: []string{"sh"}, command: shell[1:]},
		{entrypoint: []string{"", "sh"}, command: shell[1:], refusal: notFound},
		{entrypoint: []string{"", ""}, command: shell, refusal: notFound},
		{entrypoint: []string{" "}, command: shell, refusal: notFound},
		// An empty command word is not skipped.
		{entrypoint: []string{""}, cmd: []string{""}, refusal: notFound},
	} {
		layout := NewMicrovmLayout(t.TempDir())
		id := fmt.Sprintf("%064d", index)
		microvmWriteTestImage(t, layout, id, microvmTestHostArchitecture(t))
		image, err := MicrovmImageConfigRead(layout, id)
		if err != nil {
			t.Fatal(err)
		}
		image.Entrypoint, image.Cmd = testCase.entrypoint, testCase.cmd
		if err := MicrovmWriteJSONAtomic(filepath.Join(layout.Image(id), "config.json"), image); err != nil {
			t.Fatal(err)
		}

		state, err := MicrovmBuildState(layout, MicrovmRunSpec{Command: testCase.command}, id, 0)
		if err == nil {
			// microvmLaunch sends the guest agent this command.
			argv := slices.Concat(state.Entrypoint, state.Cmd)
			harness := newMicrovmHarness()
			_, err = harness.client(t).Start(MicrovmStartRequest{Argv: argv})
			if err == nil {
				// The agent logs the command's exit to stderr, which a later
				// test captures.
				microvmWaitFor(t, harness.system.poweredOff.Load)
			}
		}
		if testCase.refusal == "" && err != nil ||
			testCase.refusal != "" && (err == nil || !strings.Contains(err.Error(), testCase.refusal)) {
			t.Errorf("entrypoint %q, image command %q, command %q: want refusal %q, got %v",
				testCase.entrypoint, testCase.cmd, testCase.command, testCase.refusal, err)
		}
	}
}
