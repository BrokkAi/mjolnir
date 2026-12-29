// Port of the #[cfg(test)] items of mj-controller/src/controller/checkpoint/mirror_source.rs.

package controller

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Rust: `Controller::mirror_repair_archive`, a test-only entry the repair
// tests call with a stored generation.
func (c *Controller) mirrorRepairArchive(record *core.SessionRecord, generation *store.SessionMirrorRecord, repositoryOnly bool) (checkpoint.TransientArchive, error) {
	var manifest checkpoint.Manifest
	data, digest, err := generation.ReadManifest()
	if err != nil {
		return checkpoint.TransientArchive{}, err
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return checkpoint.TransientArchive{}, err
	}
	directory := core.CurrentDataLayout().SessionMirrorBuildDir(record.ID, "")
	verified, err := checkpoint.VerifyPublishedMirror(context.Background(), directory, manifest)
	if err != nil {
		return checkpoint.TransientArchive{}, err
	}
	selected := newSelectedMirror(generation, digest)
	selection := restoreSelection{
		Source:              restoreSourceMirror{value: selected},
		MissingRepositories: nil,
		Failures:            nil,
		Archive:             nil,
		Mirror:              verified,
		MirrorFields:        nil,
	}
	return c.mirrorRepairArchiveSelected(context.Background(), record, &selected, repositoryOnly, &selection)
}

// A mirror names the harness and profile that wrote its native history, not
// the ones the session names later. A Resume to another profile that fails
// before a new publication leaves the session on that profile with the old
// mirror, and the next Resume must still read the mirror as the old
// profile's. A Rename follows the profile.
func TestMirrorArchivesNameTheHarnessAndProfileThatCapturedThem(t *testing.T) {
	const child = "MJ_MIRROR_CAPTURE_IDENTITY_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller", t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	session := store.CheckpointTestSession("mirror-capture")
	session.State = core.SessionStateError
	requireNoError(t, store.SaveSession(&session))
	config := core.DefaultConfig()
	config.Bundles[session.BundleID] = store.LocalBundle("/project")
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	controller := &Controller{Config: config, State: state}
	root := core.CurrentDataLayout().SessionMirrorBuildDir(session.ID, "")
	requireNoError(t, os.MkdirAll(root, 0o777))
	data := []byte("{}\n")
	requireNoError(t, os.WriteFile(filepath.Join(root, "log"), data, 0o666))
	manifest := checkpoint.Manifest{
		Files:               []checkpoint.ManifestFile{repairManifestFile("native/sessions/rollout.jsonl", core.SyncTypeAppendLog, "log", uint64(len(data)), nil, []string{repairSha256Hex(data)})},
		RepositoriesCovered: []string{},
		Trigger:             "test",
		Git:                 core.GitCaptureBorrowed{},
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitNotices:          []string{},
	}
	publishTestGeneration(t, session.ID, 1, "one", mustMarshalManifest(t, &manifest))
	// The session moves to another harness and profile without publishing.
	session.HarnessKind = core.HarnessKindClaude
	session.LastProfile = "claude"
	requireNoError(t, store.SaveSession(&session))
	controller.State.Sessions.Insert(session.ID, session)
	captured := func(step string, kind core.HarnessKind, profile string) {
		t.Helper()
		generation, err := store.LoadPublishedGeneration(session.ID)
		requireNoError(t, err)
		archive, err := controller.mirrorRepairArchive(&session, generation, false)
		requireNoError(t, err)
		defer archive.Close() //nolint:errcheck // test archive
		verified, err := checkpoint.ReadArchiveVerified(archive.Path)
		requireNoError(t, err)
		if got := verified.Manifest.Session; got.HarnessKind != kind || got.ProfileID != profile {
			t.Fatalf("%s: archive names %s/%s, want %s/%s", step, got.HarnessKind, got.ProfileID, kind, profile)
		}
	}
	captured("after the session changed profile", core.HarnessKindCodex, "codex")
	_, err := store.RenameProfileReferences("codex", "renamed")
	requireNoError(t, err)
	captured("after a rename of the capturing profile", core.HarnessKindCodex, "renamed")
}
