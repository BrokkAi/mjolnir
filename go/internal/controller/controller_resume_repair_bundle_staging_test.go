//go:build !windows

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// bundleRecoveryExecutor runs an SSH-bare target's commands on this
// computer, except that the worker's restore-checkpoint step runs in this
// process. Durable cases connect to a seeded relay and interrupt one pass.
type bundleRecoveryExecutor struct {
	core.ProcessExecutor
	rebuilt   bool
	workerRan bool
	workerErr error
	boot      string
	interrupt string
	swapped   bool
	publishes int
	mirror    string
	observe   func(purpose, script string)
	// Inject a settings change or staging failure between passes.
	afterPrepare func(*PreparedWorker)
}

var (
	errCheckoutInterrupted   = errors.New("checkout recovery interrupted")
	errPrepareCheckoutWorker = errors.New("prepare checkout worker")
	errStageCheckoutWorker   = errors.New("stage checkout worker")
)

func (e *bundleRecoveryExecutor) ShutdownInterrupted() bool { return e.interrupt != "" }
func (e *bundleRecoveryExecutor) EndResumableWork(label string) error {
	if e.interrupt == "after command" && e.workerRan {
		return errCheckoutInterrupted
	}
	return e.ProcessExecutor.EndResumableWork(label)
}

func (e *bundleRecoveryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	script := ""
	if len(command.Args) > 0 {
		script = command.Args[len(command.Args)-1]
	}
	if e.observe != nil {
		e.observe(command.Purpose, script)
	}
	if spec := regexp.MustCompile(`'restore-checkpoint' '--spec' '([^']+)' '--missing-checkout'`).FindStringSubmatch(script); spec != nil {
		// ssh starts the command in the remote home directory.
		if e.interrupt == "before command" {
			return core.CommandOutput{}, errCheckoutInterrupted
		}
		e.workerRan = true
		e.workerErr = worker.RestoreCheckoutFromSpecFile(filepath.Join(os.Getenv("HOME"), spec[1]))
		if e.workerErr != nil {
			return core.CommandOutput{Status: 1, Stderr: []byte(e.workerErr.Error())}, nil
		}
		e.publishes++
		if e.mirror != "" {
			if err := os.RemoveAll(e.mirror); err != nil {
				return core.CommandOutput{}, err
			}
		}
		if e.interrupt == "crash" || e.interrupt == "ready" {
			return core.CommandOutput{}, errCheckoutInterrupted
		}
		return core.CommandOutput{}, nil
	}
	if command.Purpose == "rebuild missing parent relay from durable state" {
		root := filepath.Join(os.Getenv("HOME"), core.SshBareWorkerRoot(core.SshHostOsPosix, core.LatchRelaySession))
		seed := filepath.Join(root, "resume-parent-current-seed.json")
		e.rebuilt = true
		return core.CommandOutput{}, worker.RestoreMissingFromSpecFile(filepath.Join(root, "resume-parent-recovery.json"), &seed)
	}
	if command.Purpose == "stop Mjolnir worker daemon" && e.interrupt == "stop" {
		return core.CommandOutput{}, errCheckoutInterrupted
	}
	if command.Purpose == "start detached Mjolnir worker" {
		if e.boot == "dead" && e.rebuilt {
			e.boot = "new"
			return core.CommandOutput{}, nil
		}
		if e.swapped || e.publishes == 0 || (e.boot != "old" && e.boot != unidentifiedParentBoot) || !slices.Contains(core.UpgradeActiveLabels(), checkoutSwapLabel) {
			return core.CommandOutput{}, errors.New("unexpected swap")
		}
		e.swapped = true
	}
	if e.boot != "" {
		switch command.Purpose {
		case "probe Mjolnir worker daemon liveness":
			if e.workerRan && e.interrupt == "published" {
				row, err := store.LoadSessionResumeIntent(core.LatchRelaySession)
				if err != nil {
					return core.CommandOutput{}, err
				}
				if row.Phase == store.SessionResumePhaseCheckoutPublished {
					return core.CommandOutput{}, errCheckoutInterrupted
				}
			}
			if e.boot == "dead" {
				return core.CommandOutput{Stdout: []byte("dead\n")}, nil
			}
			return core.CommandOutput{Stdout: []byte("alive\n")}, nil
		case "probe worker state":
			launchID := e.boot
			if launchID == unidentifiedParentBoot {
				launchID = ""
			}
			return core.CommandOutput{Stdout: []byte(fmt.Sprintf(`{"startup":{"launch_id":%q,"step":"ready","steps":[]},"exit":null,"pids":[1]}`, launchID))}, nil
		}
	}
	if command.Purpose == "probe Mjolnir worker daemon liveness" {
		if !e.workerRan {
			return core.CommandOutput{Stdout: []byte("dead\n")}, nil
		}
		return core.CommandOutput{Status: 1, Stderr: []byte("liveness is not part of this test")}, nil
	}
	return e.ProcessExecutor.Execute(command)
}

// A bundle's destinations are paths inside the session's workspace. One that
// names the worker's ready marker in the staging directory must still be
// recovered, not mistaken for the marker (#2795).
func TestMissingBundleCheckoutRecoveryPublishesADestinationNamedLikeTheReadyMarker(t *testing.T) {
	exerciseBundleCheckout(t, "", "", false)
}

func TestReadyCheckoutRefusesDifferentCheckpointBeforeAcceptance(t *testing.T) {
	exerciseBundleCheckout(t, "stale", "old", false)
}

func TestReadyCheckoutRefusesHeldAccountBeforeAcceptance(t *testing.T) {
	exerciseBundleCheckout(t, "held", "old", false)
}

func TestLiveCheckoutStagesReplacementBeforeWorkerPermit(t *testing.T) {
	exerciseBundleCheckout(t, "published", "old", false)
}

func TestLiveCheckoutReplaysReopenedKeptTarget(t *testing.T) {
	exerciseBundleCheckout(t, "reopened", "old", false)
}

func TestLiveCheckoutFailedStopKeepsParentFiles(t *testing.T) {
	exerciseBundleCheckout(t, "stop", "old", false)
}

func TestCheckoutRecoveryReplacesLiveLegacyWorker(t *testing.T) {
	exerciseBundleCheckout(t, "published", unidentifiedParentBoot, false)
}

// Both recovery phases validate the preparation before using the pin.
func TestReadyLiveCheckoutHandlesStaleWorkerPreparation(t *testing.T) {
	for _, variant := range []string{"changed", "failed", "nolaunch"} {
		t.Run(variant, func(t *testing.T) { exerciseBundleCheckout(t, "ready:"+variant, "old", false) })
	}
}

func TestPublishedLiveCheckoutHandlesStaleWorkerPreparation(t *testing.T) {
	for _, variant := range []string{"changed", "failed", "nolaunch"} {
		t.Run(variant, func(t *testing.T) { exerciseBundleCheckout(t, "published:"+variant, "old", false) })
	}
}

// A staging failure can predate reading the launch, or follow it and
// become stale along with a subsequent edit to the session settings.
func staleWorkerPreparation(t *testing.T, c *Controller, id, variant string) func(*PreparedWorker) {
	return func(p *PreparedWorker) {
		if variant == "nolaunch" {
			p.Launch, p.Err = nil, errStageCheckoutWorker
			return
		}
		c.State.Sessions.GetMut(id).NoGithubCredentials = true
		current, err := c.currentWorkerLaunchConfig(id, &p.Backend)
		requireNoError(t, err)
		if same, err := workerLaunchConfigsEqual(&current, p.Launch); err != nil || same {
			t.Fatalf("the setting change left the launch settings alone: %v", err)
		}
		if variant == "failed" {
			p.Err = errStageCheckoutWorker
		}
	}
}

func TestReplayedCheckoutRecoverySwapsOnlyTheBootThatPredatesIt(t *testing.T) {
	for _, tc := range []struct {
		at, boot    string
		replacement bool
	}{
		{"before command", "old", false},
		{"after command", "old", false},
		{"ready", "old", false},
		{"crash", "old", false},
		{"published", "old", true},
		{"published", "dead", true},
	} {
		t.Run(fmt.Sprintf("%s-%s-replaced-%t", tc.at, tc.boot, tc.replacement), func(t *testing.T) { exerciseBundleCheckout(t, tc.at, tc.boot, tc.replacement) })
	}
}

func exerciseBundleCheckout(t *testing.T, at, boot string, replacement bool) {
	const child = "MJ_BUNDLE_MARKER_DESTINATION_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::repair::bundle_staging_tests", t.Name())).
			Env(child, "1").
			Env(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion)).
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	at, variant, _ := strings.Cut(at, ":")
	reopened := at == "reopened"
	if reopened {
		at = "published"
	}
	held := at == "held"
	stale := at == "stale"
	if held || stale {
		at = "ready"
	}
	// The primary checkout and the other checkouts are staged by separate
	// code, so each case puts the marker's name on one of them. A legacy case
	// starts from a recovery that a daemon from before #2795 planned and left
	// unfinished: its saved specification staged the checkouts at the top of
	// the staging directory, and the checkout named like the marker was cloned
	// there. That recovery can never finish, so Resume must stage it again
	// (#3108), but only when it is this session's recovery from the selected
	// recovery copy; one from another copy is kept untouched.
	for index, test := range []struct {
		name, primary, second string
		legacy, otherCopy     bool
		durable               bool
	}{
		{"under the marker for another repository", "project", ".mj-checkouts-restored/sub", false, false, false},
		{"the marker for the primary repository", ".mj-checkouts-restored", "second", false, false, false},
		{"under the marker for another repository, after a recovery from before #2795", "project", ".mj-checkouts-restored/sub", true, false, false},
		{"the marker for the primary repository, after a recovery from before #2795", ".mj-checkouts-restored", "second", true, false, false},
		{"the marker for the primary repository, after a recovery from before #2795 from another copy", ".mj-checkouts-restored", "second", true, true, false},
		{"durable checkout recovery", "project", ".mj-checkouts-restored/sub", false, false, true},
	} {
		if test.durable != (at != "") {
			continue
		}
		t.Run(test.name, func(t *testing.T) {
			sessionID := strings.Repeat(string("abcdef"[index]), 32)
			if test.durable {
				sessionID = core.LatchRelaySession
			}
			temp := t.TempDir()
			type repository struct {
				id, destination, origin, source, head string
			}
			repositories := []repository{{id: "project", destination: test.primary}, {id: "second", destination: test.second}}
			bundle := core.ProjectBundle{PrimaryRepo: "project"}
			for i := range repositories {
				r := &repositories[i]
				r.origin = filepath.Join(temp, r.id+".git")
				r.source = filepath.Join(temp, r.id+"-source")
				repairGit(t, temp, "init", "--bare", r.origin)
				repairGit(t, temp, "clone", "-c", "core.autocrlf=false", r.origin, r.source)
				repairGit(t, r.source, "config", "user.email", "test@example.com")
				repairGit(t, r.source, "config", "user.name", "Test")
				requireNoError(t, os.WriteFile(filepath.Join(r.source, "tracked"), []byte("base\n"), 0o666))
				repairGit(t, r.source, "add", "tracked")
				repairGit(t, r.source, "commit", "-m", "base")
				repairGit(t, r.source, "push", "origin", "HEAD")
				// A bundle's repositories are cloned from network remotes; this one
				// is reached through the ssh stand-in below.
				repairGit(t, r.source, "remote", "set-url", "origin", "git@builder.invalid:"+r.origin)
				requireNoError(t, os.WriteFile(filepath.Join(r.source, "tracked"), []byte(r.id+" commit\n"), 0o666))
				repairGit(t, r.source, "commit", "-am", "unpushed")
				r.head = repairGit(t, r.source, "rev-parse", "HEAD")
				requireNoError(t, os.WriteFile(filepath.Join(r.source, "tracked"), []byte(r.id+" edited\n"), 0o666))
				local := r.source
				bundle.Repositories = append(bundle.Repositories, core.ProjectRepository{ID: r.id, Local: &local, Destination: r.destination})
			}

			// A bundle session on an SSH-bare target whose workspace is gone.
			home := filepath.Join(temp, "profile")
			requireNoError(t, os.MkdirAll(home, 0o777))
			requireNoError(t, os.WriteFile(filepath.Join(home, "settings.json"), []byte("{}"), 0o666))
			requireNoError(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0o666))
			// The target is this computer, reached through an ssh that runs the
			// command line in HOME, so the worker's root and the workspace are
			// directories of this test.
			bin, ssh := filepath.Join(temp, "bin"), filepath.Join(temp, "ssh-home")
			requireNoError(t, os.MkdirAll(ssh, 0o777))
			requireNoError(t, os.MkdirAll(bin, 0o777))
			core.InstallScriptOnlyFake(bin, "ssh", "for last; do :; done\ncd \"$HOME\" && exec sh -c \"$last\"\n")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("HOME", ssh)
			core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
			t.Cleanup(func() { core.SetSSHConnectionSharingForTest(nil) })
			workspace := filepath.Join(temp, "workspace", sessionID)
			// The installed worker is the test dispatcher, which runs this script
			// for every command the recovery gives it other than the ones the
			// executor answers.
			workerRoot := filepath.Join(ssh, core.SshBareWorkerRoot(core.SshHostOsPosix, sessionID))
			requireNoError(t, os.MkdirAll(workerRoot, 0o777))
			requireNoError(t, os.WriteFile(filepath.Join(workerRoot, "hel.script"), []byte("exit 0\n"), 0o666))
			session := store.CheckpointTestSession(sessionID)
			session.State = core.SessionStateError
			session.Checkpoint = nil
			if boot == "dead" {
				session.NativeSessionID = nil
			}
			session.TargetTemplateID = "ssh-bare"
			session.Target = core.TargetLocatorSshBare{Host: "builder.invalid", Workspace: workspace}
			config := core.DefaultConfig()
			config.Profiles[session.LastProfile] = core.NewHarnessProfile(core.HarnessKindCodex, home)
			config.Targets["ssh-bare"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "builder.invalid"}}
			runtime := core.TargetRuntimeSettingsFromTemplate(config.Targets["ssh-bare"])
			session.TargetRuntime = &runtime
			config.Bundles[session.BundleID] = bundle
			requireNoError(t, store.SaveSession(&session))

			// The mirror holds both repositories as the session last left them.
			root := core.CurrentDataLayout().SessionMirrorBuildDir(sessionID, "")
			requireNoError(t, os.MkdirAll(root, 0o777))
			var files []checkpoint.ManifestFile
			var covered []string
			for _, r := range repositories {
				pack := filepath.Join(root, r.id+"-pack")
				snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, r.source, pack, nil, nil)
				requireNoError(t, err)
				snapshot.Metadata.OriginURL = ctlStr("https://example.com/" + r.id + ".git")
				metadata, err := core.SerdeJSON(snapshot.Metadata)
				requireNoError(t, err)
				for name, data := range map[string][]byte{
					"metadata.json": metadata,
					"checkout.json": []byte(`{"checkout_subdirectory":null}`),
				} {
					requireNoError(t, os.WriteFile(filepath.Join(root, r.id+"-"+name), data, 0o666))
					files = append(files, repairManifestFile("git/"+r.id+"/"+name, core.SyncTypeWholeFile, r.id+"-"+name, uint64(len(data)), ctlStr(repairSha256Hex(data)), []string{}))
				}
				if snapshot.Pack == nil {
					t.Fatalf("%s: the snapshot has no pack", r.id)
				}
				packBytes, err := os.ReadFile(*snapshot.Pack)
				requireNoError(t, err)
				requireNoError(t, os.WriteFile(pack, packBytes, 0o666))
				files = append(files, repairManifestFile("git/"+r.id+"/pack", core.SyncTypeWholeFile, r.id+"-pack", uint64(len(packBytes)), ctlStr(repairSha256Hex(packBytes)), []string{}))
				covered = append(covered, r.id)
			}
			publishTestGeneration(t, sessionID, 1, "build", mustMarshalManifest(t, &checkpoint.Manifest{
				Files:               files,
				RepositoriesCovered: covered,
				Trigger:             "test",
				Git:                 core.GitCaptureCaptured{},
				GitOrdinals:         map[string]uint64{},
				RetainedCheckouts:   map[string]string{},
				GitNotices:          []string{},
			}))

			state := core.NewStateState()
			state.EnvironmentOwners.Insert(sessionID, sessionID)
			state.Sessions.Insert(sessionID, session)
			controller := &Controller{Config: config, State: state}
			selection, err := selectRestoreSource(&session, &controller.Config, restoreScopeGitOnly, nil)
			requireNoError(t, err)
			requireNoError(t, os.MkdirAll(workspace, 0o777))

			var legacyStage string
			if test.legacy {
				legacyStage = filepath.Join(workspace, ".mj-resume-"+sessionID+"-legacy")
				// The clone the old recovery made where the worker looks for its
				// marker.
				requireNoError(t, os.MkdirAll(filepath.Join(legacyStage, ".mj-checkouts-restored"), 0o777))
				requireNoError(t, os.WriteFile(filepath.Join(legacyStage, "left-by-the-old-recovery"), nil, 0o666))
				copyID := restoreSourceIdReceiptKey(resumeRestoreSourceId(selection.Source))
				if test.otherCopy {
					copyID = strings.Repeat("0", 64)
				}
				spec, err := core.SerdeJSON(checkpoint.CheckoutRecoverySpec{
					Version:             1,
					CheckpointSha256:    copyID,
					StagingRoot:         legacyStage,
					StagedCheckout:      filepath.Join(legacyStage, test.primary),
					DestinationCheckout: filepath.Join(workspace, test.primary),
					AdditionalCheckouts: []checkpoint.CheckoutRecoveryPublication{{
						StagedCheckout:      filepath.Join(legacyStage, test.second),
						DestinationCheckout: filepath.Join(workspace, test.second),
					}},
					Restore: checkpoint.CheckpointRestoreSpec{
						ArchivePath:         "~/" + core.SshBareWorkerRoot(core.SshHostOsPosix, sessionID) + "/resume-checkout-recovery.hel.zip",
						WorkspaceRoot:       legacyStage,
						RelayRoot:           "~/" + core.SshBareWorkerRoot(core.SshHostOsPosix, sessionID),
						HarnessHome:         home,
						RestoreRepositories: true,
						QueuePolicy:         checkpoint.QueueRestorePolicyRestore,
					},
				})
				requireNoError(t, err)
				requireNoError(t, os.WriteFile(filepath.Join(workerRoot, "resume-checkout-recovery.json"), spec, 0o666))
			}

			executor := &bundleRecoveryExecutor{}
			repair := resumeRepair{}
			if test.durable {
				environment, err := store.SessionEnvironment(sessionID)
				requireNoError(t, err)
				intent := store.SessionResumeIntent{
					SessionID: sessionID, OperationID: "resume-operation", Phase: store.SessionResumePhaseRepairing,
					BindingEnvironmentID: environment.ID, Origin: store.SessionResumeOriginOrdinary, ReopenedKept: reopened,
				}
				requireNoError(t, store.AcceptSessionResumeIntent(intent, nil))
				repair.durable = &durableRepair{intent: intent}
				executor.boot, executor.interrupt = boot, at
				if !stale {
					executor.mirror = root
				}
				enableFencedWorkerFixture(t)
				relayRoot := workerRoot
				if boot == "dead" && !replacement {
					relayRoot = t.TempDir()
				}
				relay := worker.SeedSourceRelay(relayRoot)
				requireNoError(t, os.WriteFile(filepath.Join(workerRoot, "hel.script"), []byte("if [ \"$2\" = proxy ]; then "+LatchRelayProxyCommand(relay)+"; fi\n"), 0600))
			}
			run := func(pass func(context.Context, LifecycleWorker) error) error {
				return store.WorkerTestScopeAsync(t.Context(), sessionID, func(ctx context.Context) error {
					return pass(ctx, LifecycleWorker{})
				})
			}
			if test.durable && boot != "dead" {
				run = liveCheckoutPass(t, controller, executor, workerRoot)
			}
			err = run(func(ctx context.Context, prep LifecycleWorker) error {
				_, err := controller.recoverMissingCheckout(ctx, sessionID, repair, executor, &selection, prep, nil)
				return err
			})
			if test.otherCopy {
				if err == nil || !strings.Contains(err.Error(), "pending checkout recovery identity changed") {
					t.Fatalf("recovery ended with %v, want the identity refusal", err)
				}
				if executor.workerRan {
					t.Fatal("the worker's recovery step ran")
				}
				for _, kept := range []string{".mj-checkouts-restored", "left-by-the-old-recovery"} {
					if _, err := os.Lstat(filepath.Join(legacyStage, kept)); err != nil {
						t.Errorf("the old recovery's %s was not kept: %v", kept, err)
					}
				}
				return
			}
			if test.durable {
				if !errors.Is(err, errCheckoutInterrupted) {
					t.Fatalf("interruption: %v", err)
				}
				receipt := filepath.Join(workerRoot, "resume-checkout-recovery.json")
				data, err := os.ReadFile(receipt)
				requireNoError(t, err)
				var recovery checkpoint.CheckoutRecoverySpec
				requireNoError(t, json.Unmarshal(data, &recovery))
				if at == "ready" {
					// Recreate the cut immediately before the worker's first rename.
					requireNoError(t, os.Rename(recovery.DestinationCheckout, recovery.StagedCheckout))
					for _, pub := range recovery.AdditionalCheckouts {
						requireNoError(t, os.Rename(pub.DestinationCheckout, pub.StagedCheckout))
					}
				}
				executor.interrupt = ""
				if replacement {
					executor.boot = "new"
				}
				stored, err := store.LoadSessionResumeIntent(sessionID)
				requireNoError(t, err)
				if at == "published" || at == "stop" {
					if stored.Phase != store.SessionResumePhaseCheckoutPublished || (boot == "dead") != (stored.CheckoutSwapBootID == nil) || (stored.CheckoutSwapBootID != nil && *stored.CheckoutSwapBootID != boot) {
						t.Fatalf("publication: %+v", stored)
					}
				} else if stored.Phase != store.SessionResumePhaseRepairing || stored.CheckoutSwapBootID != nil {
					t.Fatalf("premature publication: %+v", stored)
				}

				if at == "ready" {
					// A fresh Resume that names another profile is refused before
					// it is accepted, though a ready receipt waits; the replay
					// below, which takes its placement from the record, is not.
					requireNoError(t, store.DeleteSessionResumeIntent(sessionID, stored.OperationID))
					fresh := store.SessionResumeOptions{Durable: &store.SessionResumeDurable{OperationID: "fresh-operation", Origin: store.SessionResumeOriginOrdinary}}
					profile, want := "another-profile", "Resume repairs the existing environment"
					var holds AccountHolds
					if held {
						profile, want = session.LastProfile, "held"
						holds = func(id string) (l10n.Message, bool) {
							return l10n.Msg("held"), id == session.LastProfile
						}
					}
					var confirmed *core.ResumeRepositorySourceReceipt
					if stale {
						profile, want = session.LastProfile, "pending checkout recovery identity changed; all files were kept"
						confirmed = &core.ResumeRepositorySourceReceipt{CheckpointSha256: recovery.CheckpointSha256}
						recovery.CheckpointSha256 = "mirror:previous:" + strings.Repeat("0", 64)
						data, err := core.SerdeJSON(recovery)
						requireNoError(t, err)
						requireNoError(t, os.WriteFile(receipt, data, 0600))
						requireNoError(t, os.WriteFile(filepath.Join(recovery.StagingRoot, checkpoint.CheckoutRecoveryReadyMarker), []byte(recovery.CheckpointSha256), 0600))
					}
					accepted := false
					err := store.WorkerTestScopeAsync(t.Context(), sessionID, func(ctx context.Context) error {
						_, err := controller.ResumeSessionWithConfirmedLoss(ctx, sessionID, profile, "ssh-bare", fresh, confirmed, nil, executor, func() { accepted = true }, nil, LifecycleWorker{}, holds)
						return err
					})
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("fresh Resume: got %v, want %q", err, want)
					}
					row, loadErr := store.LoadSessionResumeIntent(sessionID)
					requireNoError(t, loadErr)
					if accepted || row != nil || executor.publishes != 1 {
						t.Fatalf("refused Resume: accepted=%v intent=%+v restore commands=%d, want 1", accepted, row, executor.publishes)
					}
					if stale {
						if _, err := os.Stat(recovery.DestinationCheckout); !os.IsNotExist(err) {
							t.Fatalf("unexpected checkout after refusal: %v", err)
						}
						return
					}
					requireNoError(t, store.AcceptSessionResumeIntent(*stored, nil))
				}

				options := store.SessionResumeOptions{Durable: &store.SessionResumeDurable{OperationID: repair.durable.intent.OperationID, Origin: repair.durable.intent.Origin}}
				replay := func(ctx context.Context, prep LifecycleWorker) error {
					_, err := controller.ResumeSessionWithConfirmedLoss(ctx, sessionID, "", "", options, nil, nil, executor, func() {}, nil, prep, nil)
					return err
				}
				if variant != "" {
					executor.afterPrepare = staleWorkerPreparation(t, controller, sessionID, variant)
					want := errPrepareCheckoutWorker
					if variant == "nolaunch" {
						want = errStageCheckoutWorker
					}
					before := stringOrEmpty(controller.State.Sessions.Index(sessionID).LastError)
					if err := run(replay); !errors.Is(err, want) {
						t.Fatalf("stale replay: got %v, want %v", err, want)
					}
					if after := stringOrEmpty(controller.State.Sessions.Index(sessionID).LastError); want == errPrepareCheckoutWorker && after != before {
						t.Fatalf("preparation request recorded a repair failure: %s", after)
					}
					if executor.swapped || executor.publishes != 1 {
						t.Fatalf("stale replay swapped=%v restore commands=%d", executor.swapped, executor.publishes)
					}
					if row, err := store.LoadSessionResumeIntent(sessionID); err != nil || row == nil || row.Phase != stored.Phase {
						t.Fatalf("stale replay changed the resume: %+v, %v", row, err)
					}
					if variant == "nolaunch" {
						return
					}
				}
				err = run(replay)
				requireNoError(t, err)
				row, err := store.LoadSessionResumeIntent(sessionID)
				requireNoError(t, err)
				wantPublishes := 1
				if at == "after command" || at == "crash" || at == "ready" {
					wantPublishes++
				}
				state, found, err := store.LoadSessionState(sessionID)
				requireNoError(t, err)
				if !found || state != core.SessionStateRunning || executor.publishes != wantPublishes {
					t.Fatalf("state=%v restore commands=%d want %d", state, executor.publishes, wantPublishes)
				}
				if row == nil || row.Phase != store.SessionResumePhasePostRunning || executor.swapped != (boot != "dead" && !replacement) || executor.rebuilt != (boot == "dead" && !replacement) {
					t.Fatalf("row=%+v swapped=%v", row, executor.swapped)
				}
				// The daemon owns retirement once the controller returns Running.
				requireNoError(t, store.DeleteSessionResumeIntent(sessionID, row.OperationID))
				rows, err := store.LoadSessionResumeIntents()
				requireNoError(t, err)
				if len(rows) != 0 {
					t.Fatalf("unsettled resume: %+v", rows)
				}
				if _, err := os.Stat(recovery.StagingRoot); !os.IsNotExist(err) {
					t.Fatalf("stage: %v", err)
				}
				if _, err := os.Stat(receipt); !os.IsNotExist(err) {
					t.Fatalf("receipt: %v", err)
				}
			}
			// Non-durable cases stop at the first liveness probe after publication.
			if !executor.workerRan {
				t.Fatalf("the worker's recovery step never ran; the recovery ended with: %v", err)
			}
			if executor.workerErr != nil {
				t.Fatalf("the worker's recovery step failed: %v", executor.workerErr)
			}
			if err != nil {
				t.Logf("recovery ended with: %v", err)
			}
			for _, r := range repositories {
				checkout := filepath.Join(workspace, r.destination)
				if got := repairGit(t, checkout, "rev-parse", "HEAD"); got != r.head {
					t.Errorf("%s: HEAD = %s, want %s", r.id, got, r.head)
				}
				tracked, err := os.ReadFile(filepath.Join(checkout, "tracked"))
				requireNoError(t, err)
				if string(tracked) != r.id+" edited\n" {
					t.Errorf("%s: tracked = %q", r.id, tracked)
				}
			}
			if test.legacy {
				if _, err := os.Lstat(legacyStage); !os.IsNotExist(err) {
					t.Errorf("the old recovery's staging directory was kept: %v", err)
				}
			}
		})
	}
}

// Exercise both the interrupted publication and the replay with independent
// private workers, just as a daemon handoff discards the first preparation.
func liveCheckoutPass(t *testing.T, c *Controller, e *bundleRecoveryExecutor, root string) func(func(context.Context, LifecycleWorker) error) error {
	const id = core.LatchRelaySession
	home := os.Getenv("HOME")
	profile := filepath.Join(home, core.RemoteProfilesDirectory, id)
	requireNoError(t, os.MkdirAll(profile, 0700))
	dispatcher, err := os.ReadFile(core.FakeWorkerDispatcher())
	requireNoError(t, err)
	files := map[string]string{
		filepath.Join(root, "hel"):                                 string(dispatcher) + "\n# live worker\n",
		filepath.Join(root, core.CurrentWorkerSettingsName(false)): `{"live":true}`,
		filepath.Join(profile, "auth.json"):                        `{"live":true}`,
	}
	for path, data := range files {
		requireNoError(t, os.WriteFile(path, []byte(data), 0700))
	}
	checkLive := func(when string) {
		for path, want := range files {
			if data, err := os.ReadFile(path); err != nil || string(data) != want {
				t.Errorf("%s: live %s changed before idle reservation", when, filepath.Base(path))
			}
		}
	}
	return func(pass func(context.Context, LifecycleWorker) error) error {
		admitted := func(prep LifecycleWorker) error {
			return store.WorkerTestScopeAsync(t.Context(), id, func(ctx context.Context) error { return pass(ctx, prep) })
		}
		var preparing, harness, promoted, inSwap bool
		var pin string
		e.observe = func(purpose, script string) {
			swap := slices.Contains(core.UpgradeActiveLabels(), checkoutSwapLabel)
			if swap && !inSwap {
				checkLive("entering swap")
				inSwap = true
			}
			switch purpose {
			case "prepare exact managed harness", "prepare exact managed harness before worker startup", "link shared Mjolnir worker into session", "stage replacement Mjolnir worker":
				if !preparing || swap {
					t.Errorf("%q during admitted pass or swap", purpose)
				}
				if purpose == "prepare exact managed harness" {
					// The fake dispatcher reads its behavior beside the private binary.
					dirs, err := filepath.Glob(filepath.Join(root, "harness-prepare-*"))
					if err != nil || len(dirs) != 1 {
						t.Fatalf("private harness preparation: %v, %v", dirs, err)
					}
					requireNoError(t, os.WriteFile(filepath.Join(dirs[0], "hel.script"), []byte(`test "$2" = prepare-harness && test -s "$4"`), 0600))
					harness = true
				}
			case "stop Mjolnir worker daemon":
				checkLive("stop")
				if !swap || pin == "" || !strings.Contains(script, "'"+pin+"' 'worker' 'stop'") {
					t.Errorf("stop did not use private worker %q under swap", pin)
				}
			case "install the prepared Mjolnir worker":
				promoted = true
				if !swap {
					t.Error("promoted worker outside checkout swap")
				}
			case "publish recovered checkout without replacement":
				checkLive("checkout publication")
				if pin == "" || !strings.Contains(script, "'"+pin+"' 'worker' 'restore-checkpoint'") {
					t.Errorf("restore did not run private worker %q", pin)
				}
			}
		}
		request := errPrepareCheckoutWorker
		err := admitted(LifecycleWorker{Request: request, CheckoutRequest: request})
		if e.boot == "new" {
			return err
		}
		if !errors.Is(err, request) {
			t.Fatalf("expected preparation request, got %v", err)
		}
		preparing = true
		p := c.PrepareRestartWorker(t.Context(), id, e)
		preparing = false
		defer func() {
			p.Close()
			if dirs, err := filepath.Glob(filepath.Join(root, "harness-prepare-*")); err != nil || len(dirs) != 0 {
				t.Errorf("private harness staging after close: %v, %v", dirs, err)
			}
			if p.Candidate != nil {
				if _, err := os.Lstat(filepath.Join(root, p.Candidate.Name())); !os.IsNotExist(err) {
					t.Errorf("private worker still present after close: %v", err)
				}
			}
			if e.swapped != promoted {
				t.Errorf("worker promotion=%v, swapped=%v", promoted, e.swapped)
			}
			if !e.swapped {
				checkLive("interrupted recovery")
			}
		}()
		requireNoError(t, p.Err)
		if !harness || p.Candidate == nil {
			t.Fatal("missing private harness or worker preparation")
		}
		pin, err = p.Candidate.Executable()
		requireNoError(t, err)
		if _, err := os.Stat(filepath.Join(home, pin)); err != nil {
			t.Fatal(err)
		}
		script := filepath.Join(home, pin) + ".script"
		requireNoError(t, os.Link(filepath.Join(root, "hel.script"), script))
		defer func() { requireNoError(t, os.Remove(script)) }()
		checkLive("private staging")
		if hook := e.afterPrepare; hook != nil {
			e.afterPrepare = nil
			hook(p)
		}
		return admitted(LifecycleWorker{Prepared: p, CheckoutRequest: request})
	}
}
