package controller

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	for _, tc := range []struct {
		name            string
		session         core.SessionRecord
		profile, target string
		absent          bool
	}{
		{"other profile", original, "other", "lost-host", false},
		{"managed to other target", managed, "codex", "podman", false},
		{"local raw to container", local, "codex", "podman", false},
		{"absent environment", local, "other", "podman", true},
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
					answer = "alive"
					if tc.absent {
						answer = "dead"
					}
				case "probe retained environment directory":
					if !tc.absent && strings.Contains(strings.Join(cmd.Args, " "), home) {
						return core.CommandOutput{Status: 1}, nil
					}
					answer = "present"
					if tc.absent {
						answer = "absent"
					}
				case "probe Mjolnir worker root":
					answer = "recoverable"
					if tc.absent {
						answer = "absent"
					}
				}
				if cmd.Program == "git" || admitted.Load() {
					return git.Execute(cmd)
				}
				return core.CommandOutput{Stdout: []byte(answer)}, nil
			}}
			webErr := c.PreflightResumeRepair(ctx, id, &tc.profile, tc.target, executor)
			result, previewErr := c.PreflightResumeRepositorySources(ctx, id, &tc.profile, tc.target, executor)
			_, err = store.WorkerTestScopeAsync(ctx, id, func(ctx context.Context) preflightResumeOutcome {
				materialized, err := c.ResumeSessionWithConfirmedLoss(ctx, id, tc.profile, tc.target, store.SessionResumeOptions{}, nil, reachable, executor, func() { admitted.Store(true) }, nil, LifecycleWorker{})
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
