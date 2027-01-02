package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestResumeRepairPreflightMatchesAdmission(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	c, id, _, remote, _ := mirroredRawHost(t)
	original := *c.State.Sessions.GetShared(id)
	for _, profile := range []string{"codex", "other"} {
		c.Config.Profiles[profile] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	}
	reachable, err := ClassifyTargetLoss(c, id, preflightProbe(0))
	requireNoError(t, err)
	managed := original
	managed.ProjectDirectory = nil
	local := original
	local.MachineID = nil
	local.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), id)}
	local.TargetTemplateID = "local-raw"
	c.Config.Targets["local-raw"] = core.TargetTemplateLocalBare{}
	absent := local
	if core.ThisMachineOS().IsWindows() {
		// Only the POSIX SSH host can restore into Linux Podman from Windows.
		absent = original
	}
	for _, tc := range []struct {
		name               string
		session            core.SessionRecord
		profile, target    string
		checkout, native   string
		liveness, recovery string
		absent             bool
	}{
		{"other profile", original, "other", "lost-host", "present", "", "alive", "recoverable", false},
		{"managed to other target", managed, "codex", "podman", "present", "", "alive", "recoverable", false},
		{"local raw to container", local, "codex", "podman", "present", "", "alive", "recoverable", false},
		{"live worker only", original, "other", "lost-host", "absent", "absent", "alive", "nothing", false},
		{"starting worker only", original, "other", "lost-host", "absent", "absent", "starting", "nothing", false},
		{"parent runtime only", original, "other", "lost-host", "absent", "absent", "dead", "recoverable", false},
		{"native home only", original, "other", "lost-host", "absent", "present", "dead", "nothing", false},
		{"absent environment", absent, "other", "podman", "absent", "absent", "dead", "absent", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireNoError(t, store.SaveSession(&tc.session))
			c.State.Sessions.Insert(id, tc.session)
			var admitted atomic.Bool
			git := preflightStopAfterAdmission(&admitted, remote)
			ctx := context.Background()
			backend, _, err := c.workerPlacement(ctx, id)
			requireNoError(t, err)
			home := targets.TargetProfileHomeForKind(&backend, id, core.HarnessKindCodex)
			executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				var answer string
				switch cmd.Purpose {
				case "probe Mjolnir worker daemon liveness":
					answer = tc.liveness
				case "probe retained environment directory":
					answer = tc.checkout
					if strings.Contains(strings.Join(cmd.Args, " "), home) {
						if tc.native == "" {
							return core.CommandOutput{Status: 1}, nil
						}
						answer = tc.native
					}
				case "probe Mjolnir worker root":
					answer = tc.recovery
				}
				if cmd.Program == "git" || admitted.Load() {
					return git.Execute(cmd)
				}
				return core.CommandOutput{Stdout: []byte(answer)}, nil
			}}
			classification := reachable
			if tc.absent && tc.session.MachineID != nil {
				machines := c.Config.Machines
				c.Config.Machines = nil
				defer func() { c.Config.Machines = machines }()
				classification, err = ClassifyTargetLoss(c, id, executor)
				requireNoError(t, err)
			}
			_, webErr := c.PreflightResumeRepair(ctx, id, &tc.profile, tc.target, executor)
			result, previewErr := c.PreflightResumeRepositorySources(ctx, id, &tc.profile, tc.target, executor)
			_, err = store.WorkerTestScopeAsync(ctx, id, func(ctx context.Context) preflightResumeOutcome {
				materialized, err := c.ResumeSessionWithConfirmedLoss(ctx, id, tc.profile, tc.target, store.SessionResumeOptions{}, nil, classification, executor, func() { admitted.Store(true) }, nil, LifecycleWorker{}, nil)
				return preflightResumeOutcome{materialized: materialized, err: err}
			}).unpack()
			if tc.absent {
				requireNoError(t, previewErr)
				requireNoError(t, webErr)
				if _, ok := result.(core.ResumeRepositorySourcePreflightConvertingRawCheckout); !ok {
					t.Fatalf("expected conversion, got %T", result)
				}
				if !admitted.Load() {
					t.Fatalf("restore refused: %v", err)
				}
				return
			}
			web, webOK := core.RefusalOf(webErr)
			preview, ok := core.RefusalOf(previewErr)
			refusal, refused := core.RefusalOf(err)
			if !webOK || !ok || web.Message() != preview.Message() || !preview.IsFinal() || !refused || !refusal.IsFinal() || refusal.Message() != preview.Message() || admitted.Load() {
				t.Fatalf("preflight=%v Resume=%v admitted=%v", previewErr, err, admitted.Load())
			}
		})
	}

	// A repair that starts a worker is refused for a held account before it
	// is accepted, and a reattach to a live worker, which launches nothing,
	// is not.
	t.Run("held account", func(t *testing.T) {
		requireNoError(t, store.SaveSession(&original))
		c.State.Sessions.Insert(id, original)
		held := AccountHolds(func(profileID string) (l10n.Message, bool) {
			return l10n.Msg("run `mj quota --profile %s`", profileID), true
		})
		for _, liveness := range []string{"alive", "dead"} {
			var admitted atomic.Bool
			git := preflightStopAfterAdmission(&admitted, remote)
			executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				if cmd.Program == "git" || admitted.Load() {
					return git.Execute(cmd)
				}
				answer := "present"
				switch cmd.Purpose {
				case "probe Mjolnir worker daemon liveness":
					answer = liveness
				case "probe Mjolnir worker root":
					answer = "recoverable"
				}
				return core.CommandOutput{Stdout: []byte(answer)}, nil
			}}
			// The test ends a Resume once it is accepted.
			ctx, cancel := context.WithCancel(context.Background())
			_, err := store.WorkerTestScopeAsync(ctx, id, func(ctx context.Context) preflightResumeOutcome {
				materialized, err := c.ResumeSessionWithConfirmedLoss(ctx, id, original.LastProfile, original.TargetTemplateID, store.SessionResumeOptions{}, nil, reachable, executor, func() { admitted.Store(true); cancel() }, nil, LifecycleWorker{}, held)
				return preflightResumeOutcome{materialized: materialized, err: err}
			}).unpack()
			cancel()
			refused := err != nil && strings.Contains(err.Error(), "mj quota --profile "+original.LastProfile)
			if liveness == "alive" && (refused || !admitted.Load()) {
				t.Errorf("a reattach to a live worker with a held account: admitted %v, %v", admitted.Load(), err)
			}
			if liveness == "dead" && (!refused || admitted.Load()) {
				t.Errorf("a repair that starts a worker with a held account: admitted %v, %v", admitted.Load(), err)
			}
		}
	})

	t.Run("removed machine still answers", func(t *testing.T) {
		delete(c.Config.Machines, *managed.MachineID)
		requireNoError(t, store.SaveSession(&managed))
		c.State.Sessions.Insert(id, managed)
		git := &FixtureRemoteExecutor{remote: remote}
		executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if cmd.Program == "git" {
				return git.Execute(cmd)
			}
			answer := "present"
			if cmd.Purpose == "probe Mjolnir worker root" {
				answer = "recoverable"
			}
			return core.CommandOutput{Stdout: []byte(answer)}, nil
		}}
		ctx := context.Background()
		_, err := c.PreflightResumeRepositorySources(ctx, id, nil, "podman", executor)
		if err != nil {
			t.Errorf("TUI: %v", err)
		}
		_, err = c.PreflightResumeRepositorySourcesWithToken(ctx, id, nil, "podman", nil, executor)
		if err != nil {
			t.Errorf("web: %v", err)
		}
	})
}

func TestRetainedResumeAcceptsNewerMirrorReceiptWithMissingGitBlob(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	c, id, _, remote, _ := mirroredRawHost(t)
	generation, err := store.LoadPublishedGeneration(id)
	requireNoError(t, err)
	manifest, _, err := readPublishedManifest(generation)
	requireNoError(t, err)
	manifest.Files = append(manifest.Files, mirrorConversationFile(t, id))
	preflightPublishManifest(t, id, 2, "two", manifest)
	session := c.State.Sessions.GetMut(id)
	profile, target := session.LastProfile, session.TargetTemplateID
	c.Config.Profiles[profile] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	archive := WriteNetworkCheckpointArchive(t.TempDir(), id, 0)
	archive.CreatedAt = "2020-01-01T00:00:00Z"
	session.Checkpoint = &archive
	requireNoError(t, store.SaveSession(session))

	var admitted atomic.Bool
	git := preflightStopAfterAdmission(&admitted, remote)
	probe := func(directory, root string) *ctlTestExecutor {
		return &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if cmd.Program == "git" || admitted.Load() {
				return git.Execute(cmd)
			}
			var answer string
			switch cmd.Purpose {
			case "probe Mjolnir worker daemon liveness":
				answer = "dead"
			case "probe retained environment directory":
				answer = directory
			case "read suspend record resume-parent-recovery.json":
				return core.CommandOutput{Stdout: targets.AppendSuspendProbe(nil, "resume-parent-recovery.json", []byte("{}"), 0)}, nil
			case "probe Mjolnir worker root":
				answer = root
			}
			return core.CommandOutput{Stdout: []byte(answer)}, nil
		}}
	}

	// Preflight sees an absent environment. Its concrete receipt pins the
	// mirror identity even if the checkout reappears before admission.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result, err := c.PreflightResumeRepositorySources(ctx, id, nil, target, probe("absent", "absent"))
	requireNoError(t, err)
	// Its probes also find the attached directory gone, so it asks for another
	// one and carries the receipt a launch there presents.
	missing, ok := result.(core.ResumeRepositorySourcePreflightMissingDirectory)
	if !ok || !strings.HasPrefix(missing.Receipt.CheckpointSha256, "mirror:two:") {
		t.Fatalf("expected the newer mirror receipt, got %#v", result)
	}
	receipt := missing.Receipt
	root := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	requireNoError(t, os.Remove(filepath.Join(root, "fixture-"+HostCheckoutRepository+"-metadata.json")))
	full, err := selectRestoreSource(session, &c.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if full.Archive == nil || len(full.MissingRepositories) != 0 {
		t.Fatal("a full restore should have a complete older archive")
	}

	// The checkout survives but its parent runtime needs repair. Preflight
	// now gives advisory clearance. Admission must still honor the earlier
	// receipt because losing Git data did not change the native history.
	executor := probe("present", "partial")
	_, repairErr := c.PreflightResumeRepair(ctx, id, nil, target, executor)
	requireNoError(t, repairErr)
	result, err = c.PreflightResumeRepositorySourcesWithToken(ctx, id, nil, target, nil, executor)
	requireNoError(t, err)
	if advisory, ok := result.(core.ResumeRepositorySourcePreflightReady); !ok || advisory.Value.CheckpointSha256 != "" {
		t.Fatalf("expected advisory clearance for retained checkout, got %#v", result)
	}
	reachable, err := ClassifyTargetLoss(c, id, preflightProbe(0))
	requireNoError(t, err)
	_, err = store.WorkerTestScopeAsync(ctx, id, func(ctx context.Context) preflightResumeOutcome {
		materialized, err := c.ResumeSessionWithConfirmedLoss(ctx, id, profile, target, store.SessionResumeOptions{}, &receipt, reachable, executor, func() { admitted.Store(true); cancel() }, nil, LifecycleWorker{}, nil)
		return preflightResumeOutcome{materialized: materialized, err: err}
	}).unpack()
	if !admitted.Load() {
		t.Fatalf("retained Resume rejected the mirror receipt: %v", err)
	}
}
