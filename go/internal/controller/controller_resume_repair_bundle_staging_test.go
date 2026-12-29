//go:build !windows

package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// bundleRecoveryExecutor runs an SSH-bare target's commands on this
// computer, except that the worker's restore-checkpoint step runs in this
// process and the liveness probe that follows it ends the recovery.
type bundleRecoveryExecutor struct {
	core.ProcessExecutor
	workerRan bool
	workerErr error
	// liveBoot, when set, is the launch of a live parent that predates the
	// recovery. The executor then notes the boot the Resume's row owed at the
	// moment the checkout was published, and reports the parent not running
	// once that is done.
	liveBoot      string
	sessionID     string
	owedAtPublish *string
	probedLive    bool
}

func (e *bundleRecoveryExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	script := ""
	if len(command.Args) > 0 {
		script = command.Args[len(command.Args)-1]
	}
	if spec := regexp.MustCompile(`'restore-checkpoint' '--spec' '([^']+)' '--missing-checkout'`).FindStringSubmatch(script); spec != nil {
		// ssh starts the command in the remote home directory.
		e.workerRan = true
		if e.liveBoot != "" {
			row, err := store.LoadSessionResumeIntent(e.sessionID)
			if err == nil && row != nil {
				e.owedAtPublish = row.CheckoutSwapBootID
			}
		}
		e.workerErr = worker.RestoreCheckoutFromSpecFile(filepath.Join(os.Getenv("HOME"), spec[1]))
		if e.workerErr != nil {
			return core.CommandOutput{Status: 1, Stderr: []byte(e.workerErr.Error())}, nil
		}
		return core.CommandOutput{}, nil
	}
	if e.liveBoot != "" && !e.workerRan {
		switch command.Purpose {
		case "probe Mjolnir worker daemon liveness":
			e.probedLive = true
			return core.CommandOutput{Stdout: []byte("alive\n")}, nil
		case "probe worker state":
			return core.CommandOutput{Stdout: []byte(fmt.Sprintf(`{"startup":{"launch_id":%q,"step":"ready","steps":[]},"exit":null,"pids":[1]}`, e.liveBoot))}, nil
		}
	}
	if command.Purpose == "probe Mjolnir worker daemon liveness" {
		return core.CommandOutput{Status: 1, Stderr: []byte("liveness is not part of this test")}, nil
	}
	return e.ProcessExecutor.Execute(command)
}

// A bundle's destinations are paths inside the session's workspace. One that
// names the worker's ready marker in the staging directory must still be
// recovered, not mistaken for the marker (#2795).
func TestMissingBundleCheckoutRecoveryPublishesADestinationNamedLikeTheReadyMarker(t *testing.T) {
	const child = "MJ_BUNDLE_MARKER_DESTINATION_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::repair::bundle_staging_tests", t.Name())).
			Env(child, "1").
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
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
		liveParent            bool
	}{
		{"under the marker for another repository", "project", ".mj-checkouts-restored/sub", false, false, false},
		{"the marker for the primary repository", ".mj-checkouts-restored", "second", false, false, false},
		{"under the marker for another repository, after a recovery from before #2795", "project", ".mj-checkouts-restored/sub", true, false, false},
		{"the marker for the primary repository, after a recovery from before #2795", ".mj-checkouts-restored", "second", true, false, false},
		{"the marker for the primary repository, after a recovery from before #2795 from another copy", ".mj-checkouts-restored", "second", true, true, false},
		{"a durable Resume under a live parent records its boot before publishing", "project", ".mj-checkouts-restored/sub", false, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			sessionID := strings.Repeat(string("abcdef"[index]), 32)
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
			session.TargetTemplateID = "ssh-bare"
			session.Target = core.TargetLocatorSshBare{Host: "builder.invalid", Workspace: workspace}
			config := core.DefaultConfig()
			config.Profiles[session.LastProfile] = core.NewHarnessProfile(core.HarnessKindCodex, home)
			config.Targets["ssh-bare"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "builder.invalid"}}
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
			if test.liveParent {
				environment, err := store.SessionEnvironment(sessionID)
				requireNoError(t, err)
				intent := store.SessionResumeIntent{
					SessionID: sessionID, OperationID: "resume-operation", Phase: store.SessionResumePhaseRepairing,
					BindingEnvironmentID: environment.ID, Origin: store.SessionResumeOriginOrdinary,
				}
				requireNoError(t, store.AcceptSessionResumeIntent(intent, nil))
				repair.durable = &durableRepair{intent: intent}
				executor.liveBoot, executor.sessionID = "boot-before-checkout", sessionID
			}
			err = store.WorkerTestScopeAsync(t.Context(), sessionID, func(ctx context.Context) error {
				_, err := controller.recoverMissingCheckout(ctx, sessionID, repair, executor, &selection, LifecycleWorker{})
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
			if test.liveParent && (!executor.probedLive || executor.owedAtPublish == nil || *executor.owedAtPublish != executor.liveBoot) {
				t.Fatalf("the Resume owed %v when the checkout was published (live parent probed: %v), want %q", executor.owedAtPublish, executor.probedLive, executor.liveBoot)
			}
			// The recovery ends at the liveness probe that follows the worker.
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
