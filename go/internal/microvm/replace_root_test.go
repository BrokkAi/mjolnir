//go:build linux

// Port of the tests of mj-microvm/src/replace_root.rs.

package microvm

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const microvmOldImage = "1111111111111111111111111111111111111111111111111111111111111111"
const microvmNewImage = "2222222222222222222222222222222222222222222222222222222222222222"

// microvmCopy is the plain copy the tests give apply in place of a reflink.
func microvmCopy(source, destination string) error {
	return microvmCopyFile(source, destination)
}

// microvmReplaceRootHost is a VM named `t1` on microvmOldImage with a
// workspace volume, and microvmNewImage known under the reference
// `agent:new`.
func microvmReplaceRootHost(t *testing.T) MicrovmLayout {
	t.Helper()
	layout := NewMicrovmLayout(t.TempDir())
	if err := layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	for _, image := range []struct{ id, content string }{{microvmOldImage, "old image"}, {microvmNewImage, "new image"}} {
		microvmMustMkdirAll(t, layout.Image(image.id))
		microvmMustWrite(t, filepath.Join(layout.Image(image.id), "root.ext4"), []byte(image.content))
		microvmMustWrite(t, filepath.Join(layout.Image(image.id), "config.json"), []byte("{}"))
	}
	refs := MicrovmImageRefs{Refs: map[string]string{"agent:new": microvmNewImage, "agent:old": microvmOldImage}}
	if err := refs.Write(layout); err != nil {
		t.Fatal(err)
	}
	microvmMustMkdirAll(t, layout.VM("t1"))
	microvmMustWrite(t, filepath.Join(layout.VM("t1"), microvmReplaceRootRoot), []byte("old root with session edits"))
	state := MicrovmVmState{
		Format:         MicrovmStateFormat,
		Jailed:         true,
		ID:             strings.Repeat("a", 64),
		Name:           "t1",
		Created:        "2026-11-11T00:00:00Z",
		ImageReference: "agent:old",
		ImageID:        microvmOldImage,
		Labels:         map[string]string{"dev.mj.session": "s1"},
		VCPUs:          2,
		NanoCPUs:       2_000_000_000,
		MemoryBytes:    4 << 30,
		Env:            []string{},
		User:           "0:0",
		WorkingDir:     "/workspace",
		Entrypoint:     []string{},
		Cmd:            []string{"sleep", "infinity"},
		Volumes: []MicrovmVmVolume{{
			Name:        "t1-workspace",
			Destination: "/workspace",
			ReadWrite:   true,
			Chown:       true,
		}},
		Slot:        0,
		EngineBuild: "test",
	}
	if err := state.Write(layout); err != nil {
		t.Fatal(err)
	}
	return layout
}

func microvmAccept(MicrovmLayout, string, string, string) error { return nil }

func microvmUpgradeLabels() map[string]string {
	return map[string]string{"dev.mj.container-upgrade": "op1"}
}

func microvmRootDisk(t *testing.T, layout MicrovmLayout) string {
	t.Helper()
	return microvmReadText(t, filepath.Join(layout.VM("t1"), microvmReplaceRootRoot))
}

func microvmMustRecord(t *testing.T, layout MicrovmLayout) microvmReplaceRootRecord {
	t.Helper()
	record, err := microvmReadReplaceRootRecord(layout, "t1")
	if err != nil || record == nil {
		t.Fatalf("record: %+v, %v", record, err)
	}
	return *record
}

func microvmMustState(t *testing.T, layout MicrovmLayout) MicrovmVmState {
	t.Helper()
	state, err := MicrovmVmStateRead(layout, "t1")
	if err != nil || state == nil {
		t.Fatalf("state: %+v, %v", state, err)
	}
	return *state
}

// microvmCrashAfter runs the swap's steps, in order, so a test can stop
// after any of them the way a crash would.
func microvmCrashAfter(t *testing.T, layout MicrovmLayout, steps int) {
	t.Helper()
	directory := layout.VM("t1")
	record := microvmMustRecord(t, layout)
	if steps >= 1 {
		if err := microvmCopy(MicrovmRootImage(layout, record.ImageID), filepath.Join(directory, microvmReplaceRootNext)); err != nil {
			t.Fatal(err)
		}
	}
	if steps >= 2 {
		if err := os.Rename(filepath.Join(directory, microvmReplaceRootRoot), filepath.Join(directory, microvmReplaceRootPrevious)); err != nil {
			t.Fatal(err)
		}
	}
	if steps >= 3 {
		if err := os.Rename(filepath.Join(directory, microvmReplaceRootNext), filepath.Join(directory, microvmReplaceRootRoot)); err != nil {
			t.Fatal(err)
		}
	}
}

// A crash between any two steps of the swap is finished by a second apply,
// which then changes nothing further, and release keeps the new root only.
func TestApplyFinishesAfterACrashBetweenAnyTwoSteps(t *testing.T) {
	for steps := 0; steps <= 3; steps++ {
		layout := microvmReplaceRootHost(t)
		if _, err := microvmReplaceRootStageChecked(layout, "t1", "op1", "agent:new", microvmUpgradeLabels(), microvmAccept); err != nil {
			t.Fatal(err)
		}
		microvmCrashAfter(t, layout, steps)
		seen, err := MicrovmReplaceRootObserved(layout, "t1", microvmMustState(t, layout))
		if err != nil {
			t.Fatal(err)
		}
		record := microvmMustRecord(t, layout)
		if (seen.ID == record.NewID) != (steps >= 2) {
			t.Fatalf("after %d steps the observer sees id %s", steps, seen.ID)
		}
		id, err := microvmReplaceRootApplyStopped(layout, "t1", "op1", microvmCopy)
		if err != nil {
			t.Fatalf("after %d steps: %v", steps, err)
		}
		state := microvmMustState(t, layout)
		if state.ID != id {
			t.Fatalf("after %d steps: state id %s, apply said %s", steps, state.ID, id)
		}
		if id == strings.Repeat("a", 64) {
			t.Fatal("the VM kept its id")
		}
		if state.ImageID != microvmNewImage || state.ImageReference != "agent:new" {
			t.Fatalf("image %s %s", state.ImageID, state.ImageReference)
		}
		if state.Labels["dev.mj.session"] != "s1" || state.Labels["dev.mj.container-upgrade"] != "op1" {
			t.Fatalf("labels %v", state.Labels)
		}
		if len(state.Volumes) != 1 {
			t.Fatalf("volumes %v", state.Volumes)
		}
		if got := microvmRootDisk(t, layout); got != "new image" {
			t.Fatalf("after %d steps the root disk holds %q", steps, got)
		}
		if got := microvmReadText(t, filepath.Join(layout.VM("t1"), microvmReplaceRootPrevious)); got != "old root with session edits" {
			t.Fatal(got)
		}
		again, err := microvmReplaceRootApplyStopped(layout, "t1", "op1", microvmCopy)
		if err != nil || again != id {
			t.Fatalf("second apply: %s, %v", again, err)
		}

		if err := MicrovmReplaceRootRelease(layout, "t1", "op1"); err != nil {
			t.Fatal(err)
		}
		if microvmExists(filepath.Join(layout.VM("t1"), microvmReplaceRootPrevious)) || microvmExists(filepath.Join(layout.VM("t1"), microvmReplaceRootNext)) {
			t.Fatal("release left a root disk behind")
		}
		if record, err := microvmReadReplaceRootRecord(layout, "t1"); err != nil || record != nil {
			t.Fatalf("record after release: %+v, %v", record, err)
		}
		if err := MicrovmReplaceRootRelease(layout, "t1", "op1"); err != nil {
			t.Fatal(err)
		}
		if got := microvmRootDisk(t, layout); got != "new image" {
			t.Fatal(got)
		}
	}
}

// A release before the swap (a cancelled upgrade) drops the pin and leaves
// the VM alone; a release of a swap that was interrupted is refused,
// because the old root disk is then the only one.
func TestReleaseKeepsTheOnlyRootDiskOfAnInterruptedSwap(t *testing.T) {
	layout := microvmReplaceRootHost(t)
	if _, err := microvmReplaceRootStageChecked(layout, "t1", "op1", "agent:new", microvmUpgradeLabels(), microvmAccept); err != nil {
		t.Fatal(err)
	}
	pinned, err := MicrovmPinnedImages(layout)
	if err != nil || !pinned[microvmNewImage] {
		t.Fatalf("pinned %v, %v", pinned, err)
	}
	microvmCrashAfter(t, layout, 2)
	err = MicrovmReplaceRootRelease(layout, "t1", "op1")
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("%v", err)
	}
	if !microvmExists(filepath.Join(layout.VM("t1"), microvmReplaceRootPrevious)) {
		t.Fatal("release removed the only root disk")
	}

	layout = microvmReplaceRootHost(t)
	if _, err := microvmReplaceRootStageChecked(layout, "t1", "op1", "agent:new", microvmUpgradeLabels(), microvmAccept); err != nil {
		t.Fatal(err)
	}
	if err := MicrovmReplaceRootRelease(layout, "t1", "op1"); err != nil {
		t.Fatal(err)
	}
	if pinned, err := MicrovmPinnedImages(layout); err != nil || len(pinned) != 0 {
		t.Fatalf("pinned %v, %v", pinned, err)
	}
	if got := microvmRootDisk(t, layout); got != "old root with session edits" {
		t.Fatal(got)
	}
}

// Stage is repeatable for its own operation and refuses another image for
// it.
func TestStageIsIdempotentForItsOperation(t *testing.T) {
	layout := microvmReplaceRootHost(t)
	first, err := microvmReplaceRootStageChecked(layout, "t1", "op1", "agent:new", microvmUpgradeLabels(), microvmAccept)
	if err != nil {
		t.Fatal(err)
	}
	record := microvmMustRecord(t, layout)
	if again, err := microvmReplaceRootStageChecked(layout, "t1", "op1", "agent:new", microvmUpgradeLabels(), microvmAccept); err != nil || again != first {
		t.Fatalf("restage: %s, %v", again, err)
	}
	if after := microvmMustRecord(t, layout); !reflect.DeepEqual(after, record) {
		t.Fatalf("restage rewrote the record: %+v", after)
	}
	if _, err := microvmReplaceRootStageChecked(layout, "t1", "op1", "agent:old", microvmUpgradeLabels(), microvmAccept); err == nil {
		t.Fatal("op1 staged a second image")
	}
	if _, err := microvmReplaceRootStageChecked(layout, "absent", "op1", "agent:new", microvmUpgradeLabels(), microvmAccept); err == nil {
		t.Fatal("staged a missing container")
	}
}

// microvmDisks is the VM's root disks by file name.
func microvmDisks(t *testing.T, layout MicrovmLayout) map[string]string {
	t.Helper()
	disks := map[string]string{}
	for _, name := range []string{microvmReplaceRootRoot, microvmReplaceRootPrevious, microvmReplaceRootNext} {
		if data, err := os.ReadFile(filepath.Join(layout.VM("t1"), name)); err == nil {
			disks[name] = string(data)
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	return disks
}

// A release that could not reach the host leaves the record of an upgrade
// nobody owns any more. The next upgrade's stage replaces it while it holds
// no root disk, and that upgrade then runs normally; once the old root disk
// was set aside the record keeps it, and stage refuses without touching
// either disk.
func TestStageReplacesAnAbandonedRecordUnlessItKeepsTheOldRootDisk(t *testing.T) {
	// Each case ends op1 at a point that a crash or a lost release can leave.
	cases := []struct {
		name string
		end  func(t *testing.T, layout MicrovmLayout)
		// keeps is whether the old root disk is root.previous.
		keeps bool
	}{
		{"staged", func(*testing.T, MicrovmLayout) {}, false},
		{"cloned", func(t *testing.T, layout MicrovmLayout) { microvmCrashAfter(t, layout, 1) }, false},
		{"set aside", func(t *testing.T, layout MicrovmLayout) { microvmCrashAfter(t, layout, 2) }, true},
		{"installed", func(t *testing.T, layout MicrovmLayout) { microvmCrashAfter(t, layout, 3) }, true},
		{"applied", func(t *testing.T, layout MicrovmLayout) {
			if _, err := microvmReplaceRootApplyStopped(layout, "t1", "op1", microvmCopy); err != nil {
				t.Fatal(err)
			}
		}, true},
		// A release that stopped after it deleted the old disk.
		{"applied and half released", func(t *testing.T, layout MicrovmLayout) {
			if _, err := microvmReplaceRootApplyStopped(layout, "t1", "op1", microvmCopy); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(layout.VM("t1"), microvmReplaceRootPrevious)); err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			layout := microvmReplaceRootHost(t)
			if _, err := microvmReplaceRootStageChecked(layout, "t1", "op1", "agent:new", microvmUpgradeLabels(), microvmAccept); err != nil {
				t.Fatal(err)
			}
			c.end(t, layout)
			before := microvmDisks(t, layout)
			abandoned := microvmMustRecord(t, layout)
			state := microvmMustState(t, layout)
			labels := map[string]string{"dev.mj.container-upgrade": "op2"}

			_, err := microvmReplaceRootStageChecked(layout, "t1", "op2", "agent:old", labels, microvmAccept)
			// Only an abandoned clone, which is scratch, may go.
			kept := maps.Clone(before)
			if !c.keeps {
				delete(kept, microvmReplaceRootNext)
			}
			if after := microvmDisks(t, layout); !reflect.DeepEqual(after, kept) {
				t.Fatalf("stage changed the disks from %v to %v", before, after)
			}
			if c.keeps {
				if err == nil || !strings.Contains(err.Error(), "op1") {
					t.Fatalf("stage of op2 over a kept root disk: %v", err)
				}
				if record := microvmMustRecord(t, layout); !reflect.DeepEqual(record, abandoned) {
					t.Fatalf("the refused stage rewrote the record: %+v", record)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if record := microvmMustRecord(t, layout); record.Operation != "op2" || record.ImageID != microvmOldImage || record.NewID == abandoned.NewID {
				t.Fatalf("record %+v", record)
			}
			if pinned, err := MicrovmPinnedImages(layout); err != nil || !reflect.DeepEqual(pinned, map[string]bool{microvmOldImage: true}) {
				t.Fatalf("pinned %v, %v", pinned, err)
			}
			// op1 has no say any more.
			if _, err := microvmReplaceRootApplyStopped(layout, "t1", "op1", microvmCopy); err == nil {
				t.Fatal("op1 applied over op2's stage")
			}
			if err := MicrovmReplaceRootRelease(layout, "t1", "op1"); err == nil {
				t.Fatal("op1 released op2's stage")
			}

			id, err := microvmReplaceRootApplyStopped(layout, "t1", "op2", microvmCopy)
			if err != nil {
				t.Fatal(err)
			}
			if id == state.ID {
				t.Fatal("the VM kept its id")
			}
			disks := microvmDisks(t, layout)
			if disks[microvmReplaceRootRoot] != "old image" || disks[microvmReplaceRootPrevious] != before[microvmReplaceRootRoot] {
				t.Fatalf("after op2's swap the disks are %v", disks)
			}
			if err := MicrovmReplaceRootRelease(layout, "t1", "op2"); err != nil {
				t.Fatal(err)
			}
			if disks := microvmDisks(t, layout); !reflect.DeepEqual(disks, map[string]string{microvmReplaceRootRoot: "old image"}) {
				t.Fatalf("after op2's release the disks are %v", disks)
			}
		})
	}
}

// An abandoned record that keeps the old root disk blocks the next upgrade
// only until op1 itself is finished and released, and the old disk is kept
// until then.
func TestAKeptRootDiskBlocksTheNextUpgradeUntilItsOperationIsReleased(t *testing.T) {
	layout := microvmReplaceRootHost(t)
	if _, err := microvmReplaceRootStageChecked(layout, "t1", "op1", "agent:new", microvmUpgradeLabels(), microvmAccept); err != nil {
		t.Fatal(err)
	}
	microvmCrashAfter(t, layout, 2)
	_, err := microvmReplaceRootStageChecked(layout, "t1", "op2", "agent:old", nil, microvmAccept)
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("stage over an interrupted swap: %v", err)
	}
	// Starting the VM finishes the swap, as apply does here.
	if _, err := microvmReplaceRootApplyStopped(layout, "t1", "op1", microvmCopy); err != nil {
		t.Fatal(err)
	}
	_, err = microvmReplaceRootStageChecked(layout, "t1", "op2", "agent:old", nil, microvmAccept)
	if err == nil || !strings.Contains(err.Error(), "never released") {
		t.Fatalf("stage over a kept root disk: %v", err)
	}
	if got := microvmReadText(t, filepath.Join(layout.VM("t1"), microvmReplaceRootPrevious)); got != "old root with session edits" {
		t.Fatal(got)
	}
	if err := MicrovmReplaceRootRelease(layout, "t1", "op1"); err != nil {
		t.Fatal(err)
	}
	if _, err := microvmReplaceRootStageChecked(layout, "t1", "op2", "agent:old", nil, microvmAccept); err != nil {
		t.Fatal(err)
	}
}
