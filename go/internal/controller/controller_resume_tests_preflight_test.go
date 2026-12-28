// Port of the repository-source preflight tests of
// mj-controller/src/controller/resume/tests.rs.

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// preflightIsolatedRestoreSource is `isolated_restore_source_test` of the
// Rust tests: the test runs alone in a child with its own store and the
// parent returns once the child passed.
func preflightIsolatedRestoreSource(t *testing.T) bool {
	t.Helper()
	const child = "MJ_RESTORE_SOURCE_ISOLATED_TEST"
	if _, ok := os.LookupEnv(child); ok {
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::tests", t.Name())).
		Env(child, "1").
		IsolatedStore(t.TempDir()))
	return false
}

const preflightSessionID = "0123456789abcdef0123456789abcdef"

func preflightController(config core.Config, sessions ...core.SessionRecord) *Controller {
	state := core.NewStateState()
	for _, session := range sessions {
		state.Sessions.Insert(session.ID, session)
		state.EnvironmentOwners.Insert(session.ID, session.ID)
	}
	return &Controller{State: state, Config: config}
}

func preflightReady(t *testing.T, preflight core.ResumeRepositorySourcePreflight) core.ResumeRepositorySourceReceipt {
	t.Helper()
	ready, ok := preflight.(core.ResumeRepositorySourcePreflightReady)
	if !ok {
		t.Fatalf("preflight = %#v, want ready", preflight)
	}
	return ready.Value
}

func TestResumePreflightUsesProvisioningImagePlatform(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	build := fmt.Sprintf("%s+%040x", core.PackageVersion, 0)
	core.Install(core.BuildIdentity{BuildID: build, WorkerBuildID: build, ReleaseImageCarriesWorker: true})
	t.Setenv("MJ_WORKER_BINARY", filepath.Join(t.TempDir(), "missing-worker"))
	session := store.CheckpointTestSession(preflightSessionID)
	session.State = core.SessionStateStopped
	session.BundleID = "project"
	config := ResumeCompatibilityConfig()
	config.Bundles[session.BundleID] = store.LocalBundle(t.TempDir())
	platform := "linux/ARM64"
	target := config.Targets["podman"].(core.TargetTemplateLocalPodman)
	target.ContainerTemplate.Platform = &platform
	config.Targets["podman"] = target
	config.Images.Bundles = map[string]map[string]string{session.BundleID: {"linux/arm64": core.ReleaseContainerImage}}

	installed, err := SessionTarget(&config, session.BundleID, "podman", nil)
	requireNoError(t, err)
	if installed.Container().Image != core.ReleaseContainerImage {
		t.Fatal("provisioning did not select the release image")
	}
	c := preflightController(config, session)
	requireNoError(t, c.ValidateResumeLaunch(&session, session.LastProfile, "podman", nil))

	// A release image for a different architecture cannot supply this worker.
	delete(config.Images.Bundles[session.BundleID], "linux/arm64")
	config.Images.Bundles[session.BundleID]["linux/amd64"] = core.ReleaseContainerImage
	if err := c.ValidateResumeLaunch(&session, session.LastProfile, "podman", nil); err == nil {
		t.Fatal("a worker from the wrong platform was accepted")
	}
}

func TestRawInPlacePreflightDoesNotRequireItsSyntheticBundle(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	skipWhenUnported(t, func() {
		directory := t.TempDir()
		session := store.CheckpointTestSession(preflightSessionID)
		checkpointMetadata := WriteCheckpointGateArchive(directory, preflightSessionID, 3)
		session.Checkpoint = &checkpointMetadata
		session.BundleID = "remote-project-a66373eef659f856"
		session.TargetTemplateID = "localhost"
		runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		session.TargetRuntime = &runtimeSettings
		projectDirectory := "/mnt/optane/bifrost-fird"
		session.ProjectDirectory = &projectDirectory
		config := core.DefaultConfig()
		config.Targets = map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
		// The raw checkout is still usable even though its synthetic
		// grouping bundle has disappeared from the config.
		config.Bundles = map[string]core.ProjectBundle{}
		controller := preflightController(config, session)

		preflight, err := controller.PreflightResumeRepositorySources(
			context.Background(),
			preflightSessionID, nil,
			"localhost",
			&RefusingExecutor{Value: "raw in-place preflight"},
		)
		requireNoError(t, err)
		ready, ok := preflight.(core.ResumeRepositorySourcePreflightReady)
		if !ok {
			t.Fatal("raw in-place resume unexpectedly needs a repository replacement")
		}
		if !controller.repositorySourceReceiptIsCurrent(preflightSessionID, &ready.Value, nil) {
			t.Fatal("the receipt is not current")
		}
	})
}

type barePreflightExecutor struct {
	*ctlTestExecutor
	stagingAttempts int
}

// Staged control commands yield before preparing the worker.
func (e *barePreflightExecutor) YieldAdmissionIfResumable() bool {
	e.stagingAttempts++
	return false
}

func TestNetworkResumeIgnoresHostHistoryButAnExplicitRawMoveChecksIt(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	skipWhenUnported(t, func() {
		directory := t.TempDir()
		repository := CommittedRepository(t)
		session := store.CheckpointTestSession(preflightSessionID)
		session.State = core.SessionStateStopped
		checkpointMetadata := WriteNetworkCheckpointArchive(directory, preflightSessionID, 0)
		session.Checkpoint = &checkpointMetadata
		config := ResumeCompatibilityConfig()
		config.Profiles[session.LastProfile] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
		config.Bundles["project"] = store.LocalBundle(repository)
		controller := preflightController(config, session)
		ctx := context.Background()

		preflight, err := controller.PreflightResumeRepositorySources(ctx, preflightSessionID, nil, "podman", core.ProcessExecutor{})
		requireNoError(t, err)
		preflightReady(t, preflight)

		// Exercise Move's repository check directly. Windows cannot admit a
		// Linux container to local bare Resume.
		preflight, err = controller.preflightMoveRepositorySources(controller.State.Sessions.GetShared(preflightSessionID), "local-bare", core.FixedGithubToken(nil), core.ProcessExecutor{})
		requireNoError(t, err)
		moved, ok := preflight.(core.ResumeRepositorySourcePreflightRepositoryMoved)
		if !ok {
			t.Fatal("moving into a host checkout must detect its missing archive base")
		}
		if want := strings.Repeat("a", 40); moved.Value.MissingCommit != want {
			t.Fatalf("missing commit = %q, want %q", moved.Value.MissingCommit, want)
		}
		if _, err := os.Stat(filepath.Join(repository, ".mj", "worktrees")); err == nil {
			t.Fatal("the preflight created a managed worktree")
		}

		// Hard-won: 055d8a772 review: a stale locator hid source confirmation.
		missingTarget := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Purpose == "check for Mjolnir session container" {
				return core.CommandOutput{Stdout: []byte("[]")}, nil
			}
			return core.ProcessExecutor{}.Execute(command)
		}}
		row := controller.State.Sessions.GetMut(preflightSessionID)
		row.State = core.SessionStateError
		container, err := core.ResourceName(preflightSessionID)
		requireNoError(t, err)
		row.Target = core.TargetLocatorLocalPodman{ContainerID: container, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		preflight, err = controller.preflightMoveRepositorySources(row, "local-bare", core.FixedGithubToken(nil), missingTarget)
		requireNoError(t, err)
		if _, ok := preflight.(core.ResumeRepositorySourcePreflightRepositoryMoved); !ok {
			t.Fatalf("preflight = %#v, want repository moved", preflight)
		}

		// Repairing a missing bare checkout needs the same confirmation.
		row.TargetTemplateID = "local-bare"
		row.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, preflightSessionID)}
		probes := resumeMissingCheckoutExecutor()
		check := func(t *testing.T, recovery string, profile *string, transportErr error, advisory bool) {
			t.Helper()
			missingCheckout := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if command.Program == "git" {
					return core.ProcessExecutor{}.Execute(command)
				}
				switch command.Purpose {
				case "probe Mjolnir worker daemon liveness":
					if transportErr != nil {
						return core.CommandOutput{}, transportErr
					}
					return core.CommandOutput{Status: targets.WorkerControlUnstagedStatus}, nil
				case "probe Mjolnir worker root":
					return core.CommandOutput{Stdout: []byte(recovery)}, nil
				}
				output, err := probes.Execute(command)
				if err != nil {
					t.Error(err)
				}
				return output, err
			}}
			executor := &barePreflightExecutor{ctlTestExecutor: missingCheckout}
			verify := func(result core.ResumeRepositorySourcePreflight, err error) {
				t.Helper()
				if err != nil {
					t.Error(err)
					return
				}
				if advisory {
					ready, ok := result.(core.ResumeRepositorySourcePreflightReady)
					if !ok || ready.Value.CheckpointSha256 != "" || len(ready.Value.Repositories) != 0 {
						t.Errorf("got %#v, want empty advisory receipt", result)
					}
					return
				}
				repair, ok := result.(core.ResumeRepositorySourcePreflightRepositoryMoved)
				if !ok || repair.Value.MissingCommit != moved.Value.MissingCommit {
					t.Errorf("missing bare checkout (%s): got %#v, want replacement confirmation for %s", recovery, result, moved.Value.MissingCommit)
				}
			}
			verify(controller.PreflightResumeRepositorySources(ctx, row.ID, profile, row.TargetTemplateID, executor))
			verify(controller.PreflightResumeRepositorySourcesWithToken(ctx, row.ID, profile, row.TargetTemplateID, nil, executor))
			if executor.stagingAttempts != 0 {
				t.Errorf("preflight attempted staging %d times", executor.stagingAttempts)
			}
		}
		for _, recovery := range []string{"checkout-partial", "recoverable", "partial"} {
			t.Run(recovery, func(t *testing.T) {
				check(t, recovery, nil, nil, false)
			})
		}
		other := "other"
		_, err = controller.PreflightResumeRepositorySources(ctx, preflightSessionID, &other, row.TargetTemplateID, probes)
		if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || !strings.HasPrefix(refusal.Message(), "Resume repairs the existing environment.") {
			t.Fatalf("changed profile with missing bare checkout: %v", err)
		}

		// POSIX SSH exercises legacy status 78 even on Windows, where local
		// liveness can answer without invoking the executor. A non-remote
		// archive requires the host repository base on SSH too.
		row.TargetTemplateID = "ssh-bare"
		row.Target = core.TargetLocatorSshBare{Host: "builder", Workspace: "/workers/" + row.ID}
		repo := NetworkCheckpointRepository(row.ID)
		repo.Metadata.RemoteWorkspace = false
		archive := writeCheckpointArchive(t.TempDir(), row.ID, 0, []checkpoint.RepositorySnapshot{repo}, nil)
		row.Checkpoint = &archive
		t.Run("empty root with moved repository", func(t *testing.T) {
			check(t, "nothing", nil, nil, false)
		})
		t.Run("empty root without archive", func(t *testing.T) {
			row.Checkpoint = nil
			defer func() { row.Checkpoint = &archive }()
			check(t, "nothing", nil, nil, true)
		})
		t.Run("empty root with transport error", func(t *testing.T) {
			check(t, "nothing", nil, errors.New("connection lost"), true)
		})
		t.Run("empty root with changed profile", func(t *testing.T) {
			check(t, "nothing", &other, nil, true)
		})
		t.Run("empty root with competing recovery copies", func(t *testing.T) {
			installIsolatedWriter(t)
			row.Checkpoint.CreatedAt = "2000-01-01T00:00:00Z"
			requireNoError(t, store.SaveSession(row))
			// Without worker fields the newer mirror can restore only Git.
			manifest := checkpoint.Manifest{
				Git:                 core.GitCaptureCaptured{},
				RepositoriesCovered: []string{"project"},
				Files:               slices.DeleteFunc(MirrorGitParts(row.ID, []string{"project"}), func(file checkpoint.ManifestFile) bool { return file.Path == "fields.json" }),
			}
			publishTestGeneration(t, row.ID, 1, "no-fields", mustMarshalManifest(t, &manifest))
			gitOnly, err := selectRestoreSource(row, &config, restoreScopeGitOnly, nil)
			requireNoError(t, err)
			requireMirrorSource(t, gitOnly)
			full, err := selectRestoreSource(row, &config, restoreScopeFullRestore, nil)
			requireNoError(t, err)
			requireLegacyArchiveSource(t, full)
			check(t, "nothing", nil, nil, true)
		})

	})
}

func preflightMetadata(repository core.ProjectRepository, head string) core.RepositoryMetadata {
	branch := "main"
	return core.RepositoryMetadata{
		OriginDelta:            nil,
		ReviewBaselineRef:      nil,
		ReviewRefsMetadataOnly: false,
		SavedRefs:              nil,
		StashStack:             nil,
		GitOperation:           nil,
		PushURLs:               nil,
		RemoteWorkspace:        false,
		PlainDirectory:         false,
		ID:                     repository.ID,
		RelativeDestination:    repository.Destination,
		CheckoutSubdirectory:   nil,
		Origin:                 repository.SourceLabel(),
		BaseCommit:             "",
		HeadCommit:             head,
		Branch:                 &branch,
	}
}

func TestRepositoryPreflightChecksIndependentSourcesConcurrentlyAndReceiptsAreScoped(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	skipWhenUnported(t, func() {
		barrier := newTestBarrier(2)
		executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Purpose == "list checkpoint source refs" {
				return core.CommandOutput{Stdout: []byte(strings.Repeat("a", 40) + "\trefs/heads/main\n" + strings.Repeat("b", 40) + "\trefs/heads/topic\n")}, nil
			}
			if command.Purpose == "check checkpoint base commit" {
				barrier.wait()
			}
			if command.Purpose == "list checkpoint source commits" {
				return core.CommandOutput{Stdout: []byte(strings.Repeat("a", 40) + "\n" + strings.Repeat("b", 40) + "\n")}, nil
			}
			return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
		}}

		directory := t.TempDir()
		checkpointMetadata := WriteCheckpointGateArchive(directory, preflightSessionID, 3)
		var repositories []core.ProjectRepository
		for _, id := range []string{"one", "two"} {
			local := "/origin/" + id
			repositories = append(repositories, core.ProjectRepository{
				ID:          id,
				Github:      nil,
				Local:       &local,
				Destination: id,
				GitRef:      nil,
			})
		}
		session := store.CheckpointTestSession(preflightSessionID)
		session.Checkpoint = &checkpointMetadata
		config := core.DefaultConfig()
		config.Bundles = map[string]core.ProjectBundle{
			session.BundleID: {PrimaryRepo: "one", Repositories: slices.Clone(repositories)},
		}
		controller := preflightController(config, session)
		verified := resumeRepositoryBundles{
			checkpointSHA256: restoreSourceIdReceiptKey(restoreSourceIdLegacyArchive{
				sha256:    checkpointMetadata.Sha256,
				createdAt: checkpointMetadata.CreatedAt,
			}),
		}
		for _, repository := range repositories {
			head := strings.Repeat("b", 40)
			if repository.ID == "one" {
				head = strings.Repeat("a", 40)
			}
			verified.repositories = append(verified.repositories, checkpoint.CheckpointRepositoryBundle{
				Metadata:        preflightMetadata(repository, head),
				CommittedBundle: []byte{},
			})
		}

		preflight, err := controller.preflightVerifiedRepositorySources(preflightSessionID, verified, nil, false, core.FixedGithubToken(nil), executor)
		requireNoError(t, err)
		receipt, ok := preflight.(core.ResumeRepositorySourcePreflightReady)
		if !ok {
			t.Fatal("expected repository source receipt")
		}
		if !controller.repositorySourceReceiptIsCurrent(preflightSessionID, &receipt.Value, nil) {
			t.Fatal("the receipt is not current")
		}

		for id, bundle := range controller.Config.Bundles {
			different := "/different-origin"
			bundle.Repositories[0].Local = &different
			controller.Config.Bundles[id] = bundle
			break
		}
		if controller.repositorySourceReceiptIsCurrent(preflightSessionID, &receipt.Value, nil) {
			t.Fatal("a receipt for another source is current")
		}
	})
}

// Repository source preflight looks up the session's GitHub token only for
// a fetch that uses it, once however many fetches run in parallel: a
// directory project's accepted GitHub HTTPS source does (#2923), an SSH
// source and archived provenance (no fetch) do not, and the legacy
// worktree probe decides from the archive's HTTPS origin, not the accepted
// SSH source.
func TestRepositoryPreflightTokenFollowsActualFetch(t *testing.T) {
	const https = "https://github.com/acme/widgets.git"
	const ssh = "git@github.com:acme/widgets.git"
	for _, tc := range []struct {
		name, accepted           string
		archived, legacy         bool
		wantFetches, wantLookups int32
	}{
		{"directory HTTPS", https, false, false, 2, 1},
		{"accepted SSH", ssh, false, false, 2, 0},
		{"archived provenance", https, true, false, 0, 0},
		{"legacy HTTPS origin", ssh, false, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := store.CheckpointTestSession(preflightSessionID)
			session.Project = &core.ProjectBundleSnapshot{Bundle: core.ProjectBundle{PrimaryRepo: "one"}, NetworkSources: map[string]core.NetworkGitSource{}}
			var verified resumeRepositoryBundles
			for _, id := range []string{"one", "two"} {
				local := "/origin/" + id
				repo := core.ProjectRepository{ID: id, Destination: id, Local: &local}
				session.Project.Bundle.Repositories = append(session.Project.Bundle.Repositories, repo)
				session.Project.NetworkSources[id] = core.NetworkGitSource{FetchURL: tc.accepted}
				metadata := preflightMetadata(repo, strings.Repeat("a", 40))
				metadata.RemoteWorkspace = tc.archived
				metadata.Origin = https
				verified.repositories = append(verified.repositories, checkpoint.CheckpointRepositoryBundle{Metadata: metadata})
			}
			var lookups, fetches atomic.Int32
			source := core.GithubTokenSource(func() (*string, error) {
				lookups.Add(1)
				return ctlStr("test-token"), nil
			}).Once()
			executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				if cmd.Purpose == "list checkpoint source commits" {
					return core.CommandOutput{Stdout: []byte(strings.Repeat("a", 40) + "\n")}, nil
				}
				if cmd.Purpose == "check checkpoint base commit" || cmd.Purpose == "list checkpoint source refs" {
					url := tc.accepted
					if tc.legacy {
						url = https
					}
					if !slices.Contains(cmd.Args, url) {
						t.Errorf("missing %s in %v", url, cmd.Args)
					}
					config := core.GithubTokenCredentialConfig()
					if url == https {
						if cmd.Env["GH_TOKEN"] != "test-token" || len(cmd.Args) < len(config) || !slices.Equal(cmd.Args[:len(config)], config) {
							t.Error("missing GitHub credentials")
						}
					} else if _, ok := cmd.Env["GH_TOKEN"]; ok || slices.Contains(cmd.Args, config[1]) {
						t.Error("credentials sent to SSH")
					}
					if cmd.Purpose == "list checkpoint source refs" {
						return core.CommandOutput{Stdout: []byte(strings.Repeat("a", 40) + "\trefs/heads/main\n")}, nil
					}
					fetches.Add(1)
				}
				return core.CommandOutput{}, nil
			}}
			if tc.legacy {
				path := filepath.Join(t.TempDir(), "legacy.zip")
				input := worktreeTestsArchiveInput(core.SessionManifest{ID: session.ID, HarnessKind: core.HarnessKindClaude, ProfileID: "default", HelVersion: core.PackageVersion}, "one", worktreeTestsCanonicalIdle(0, core.EventFrontierGenesisDigest, nil), []checkpoint.RepositorySnapshot{{Metadata: verified.repositories[0].Metadata}})
				_, err := checkpoint.WriteArchiveAtomic(path, &input)
				requireNoError(t, err)
				archive, err := checkpoint.ReadArchiveVerified(path)
				requireNoError(t, err)
				requireNoError(t, ensureLegacyWorktreeCrossTargetBaseOnOrigin(&session, &core.ManagedWorktree{}, path, &archive.Manifest, executor, source))
			} else {
				controller := preflightController(core.DefaultConfig(), session)
				result, err := controller.preflightVerifiedRepositorySources(session.ID, verified, nil, tc.archived, source, executor)
				requireNoError(t, err)
				preflightReady(t, result)
			}
			if fetches.Load() != tc.wantFetches || lookups.Load() != tc.wantLookups {
				t.Fatalf("fetches %d, lookups %d, want %d and %d", fetches.Load(), lookups.Load(), tc.wantFetches, tc.wantLookups)
			}
		})
	}
}

func TestRepositoryPreflightCancellationStopsAfterTipFetch(t *testing.T) {
	repo := core.ProjectRepository{ID: "widgets", Local: ctlStr(t.TempDir())}
	archived := checkpoint.CheckpointRepositoryBundle{Metadata: preflightMetadata(repo, strings.Repeat("a", 40))}
	for _, cancelled := range []error{core.ErrOperationCancelled, context.Canceled} {
		stopped := false
		executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			if stopped {
				t.Fatalf("ran %s after cancellation", cmd.Purpose)
			}
			switch cmd.Purpose {
			case "list checkpoint source refs":
				return core.CommandOutput{Stdout: []byte(archived.Metadata.HeadCommit + "\tHEAD\n")}, nil
			case "check checkpoint base commit":
				stopped = true
				return core.CommandOutput{}, cancelled
			}
			return core.CommandOutput{}, nil
		}}
		_, _, err := checkpointSourceMissingCommit(&repo, nil, &archived, executor, core.FixedGithubToken(nil))
		if !errors.Is(err, cancelled) {
			t.Fatalf("got %v, want %v", err, cancelled)
		}
	}
}

func TestRepositoryPreflightReportsRedactedFetchFailure(t *testing.T) {
	token := "secret-token"
	source := core.NetworkGitSource{FetchURL: "https://github.com/acme/widgets.git?key=secret-query"}
	repo := core.ProjectRepository{ID: "widgets", Github: ctlStr("acme/widgets")}
	archived := checkpoint.CheckpointRepositoryBundle{Metadata: preflightMetadata(repo, strings.Repeat("a", 40))}
	stderr := "fatal: remote error: upload-pack: not our ref " + archived.Metadata.HeadCommit + "\n" + source.FetchURL + " " + token
	lookups := 0
	credentials := func() (*string, error) {
		lookups++
		return &token, nil
	}
	executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if cmd.Purpose == "check checkpoint base commit" || cmd.Purpose == "list checkpoint source refs" {
			if cmd.Env["GH_TOKEN"] != token {
				t.Fatal("missing credentials")
			}
			if cmd.Purpose == "list checkpoint source refs" {
				return core.CommandOutput{Stdout: []byte(archived.Metadata.HeadCommit + "\tHEAD\n")}, nil
			}
			if slices.Contains(cmd.Args, "--depth=1") {
				if input, ok := cmd.SensitiveStdin(); !ok || string(input) != "HEAD:refs/mj-preflight/tips/0\n" {
					t.Fatalf("unexpected HEAD fetch input %q", input)
				}
				return core.CommandOutput{Status: 128, Stderr: []byte("tip unavailable")}, nil
			}
			return core.CommandOutput{Status: 128, Stderr: []byte(stderr)}, nil
		}
		return core.CommandOutput{}, nil
	}}
	_, missing, err := checkpointSourceMissingCommit(&repo, &source, &archived, executor, credentials)
	if lookups != 1 {
		t.Fatalf("HEAD probe used %d token lookups, want one", lookups)
	}
	if missing || err == nil {
		t.Fatalf("missing = %v, error = %v, want fetch failure", missing, err)
	}
	if msg := alternateErrorText(err); !strings.Contains(msg, "not our ref") || strings.Contains(msg, "secret-query") || strings.Contains(msg, token) {
		t.Fatalf("expected redacted fetch diagnostic, got %q", msg)
	}
	stderr = ""
	if _, _, err := checkpointSourceMissingCommit(&repo, &source, &archived, executor, credentials); err == nil || !strings.Contains(err.Error(), "git exited with status 128") {
		t.Fatalf("expected fetch exit status for empty stderr, got %v", err)
	}
}
