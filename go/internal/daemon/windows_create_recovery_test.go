//go:build !windows

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Hard-won: #2093: cleanup must wait for startup create recovery before removing its fixture directory.
func TestWindowsRecoveringCreatePreparesDestinationBeforeReservation(t *testing.T) {
	for _, replay := range []bool{false, true} {
		for _, oldHost := range []bool{false, true} {
			for _, mode := range []string{"normal", "repointed", "repointed-after-capacity", "preparation-failure", "destroy-race"} {
				afterCapacity := mode == "repointed-after-capacity"
				if afterCapacity && (replay || oldHost) {
					continue
				}
				repointed := mode == "repointed" || afterCapacity
				failedPreparation := mode == "preparation-failure"
				destroyRace := mode == "destroy-race"
				if destroyRace && (!replay || oldHost) {
					continue
				}
				if failedPreparation && (!replay || !oldHost) {
					continue
				}
				name := "retry"
				if replay {
					name = "startup"
				}
				if oldHost {
					name += "-old-host"
				} else {
					name += "-no-old-host"
				}
				if repointed {
					name += "-" + mode
				}
				if failedPreparation {
					name += "-preparation-failure-retry"
				}
				if destroyRace {
					name += "-destroy-race"
				}
				t.Run(name, func(t *testing.T) {
					if !isolatedTestStore(t, daemonTestsModule) {
						return
					}
					root := t.TempDir()
					defer func() {
						if t.Failed() {
							commands, _ := os.ReadFile(filepath.Join(root, "commands"))
							t.Logf("SSH commands:\n%s", commands)
						}
					}()
					bin := filepath.Join(root, "bin")
					if err := os.MkdirAll(bin, 0700); err != nil {
						t.Fatal(err)
					}
					t.Setenv("MJ_TEST_CREATE_HOSTS", root)
					if failedPreparation || (!replay && oldHost) {
						t.Setenv("MJ_TEST_FAIL_CREATE_PREPARATION", "1")
					}
					t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
					hook := "windows_create_prepared"
					if afterCapacity {
						hook = "failed_create_retry_after_capacity"
					}
					if repointed || destroyRace {
						core.EnableTestHooks()
						t.Setenv("MJ_CHAOS_ISOLATED", "1")
						if destroyRace {
							hook = "windows_create_replay_before_admission"
						}
						t.Setenv("MJ_TEST_HOOK", hook)
						t.Setenv("MJ_TEST_HOOK_DIR", root)
					}
					script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in *old.test*) host=old;; *new.test*) host=new;; *next.test*) host=next;; *child.test*) host=child;; *) host=other;; esac
printf '%s %s\n' "$host" "$*" >> "$MJ_TEST_CREATE_HOSTS/commands"
case "$*" in
 *PROCESSOR_ARCHITECTURE*)
   if [ "$host" = new ] && [ -n "$MJ_TEST_FAIL_CREATE_PREPARATION" ] && [ ! -e "$MJ_TEST_CREATE_HOSTS/restored" ]; then exit 255; fi
   printf 'AMD64\n'; exit 0;;
 *tar.exe*) cat >/dev/null; printf '%s\n' "$host" >> "$MJ_TEST_CREATE_HOSTS/uploads"; ` + core.TestShellGate(t, `"$MJ_TEST_CREATE_HOSTS/allow"`) + `
 exit 0;;
 *windows-store*publish*) : > "$MJ_TEST_CREATE_HOSTS/published-$host"; exit 0;;
 *--hel-run*)
   [ -e "$MJ_TEST_CREATE_HOSTS/published-$host" ] || { printf 'hel-run-missing\r\n'; exit 1; }
   printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2
   case "$*" in *windows-cleanup*) printf '%s\n' "$host" >> "$MJ_TEST_CREATE_HOSTS/cleanups";; *missing-control*) printf 'missing\n';; esac
   exit 0;;
 *) exit 0;;
esac
`
					core.InstallScriptOnlyFake(bin, "ssh", script)
					source := filepath.Join(root, "hel.exe")
					if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
						t.Fatal(err)
					}
					workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
						{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
					}})
					config := core.DefaultConfig()
					config.Profiles["codex"] = loggedInCodexProfile(t, filepath.Join(root, "profile"))
					config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "new.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
					config.Targets["childwin"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "child.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
					remote := "https://example.test/project.git"
					config.Bundles["project"] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Github: &remote, Destination: "app"}}}
					if err := config.Save(); err != nil {
						t.Fatal(err)
					}
					workspace, err := store.CreateWorkspace("Windows create recovery")
					if err != nil {
						t.Fatal(err)
					}
					session := runtimeTestSession("11111111111111111111111111111111", workspace.ID, core.SessionStateProvisioning)
					session.TargetTemplateID = "winbox"
					newTarget := config.Targets["winbox"]
					runtime := core.TargetRuntimeSettingsFromTemplate(newTarget)
					session.TargetRuntime = &runtime
					if destroyRace {
						session.Target = core.TargetLocatorSshBare{Host: "new.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
					}
					if oldHost {
						session.Target = core.TargetLocatorSshBare{Host: "old.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
						old := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "old.test", Os: core.SshHostOsWindows}, WorkspacePrefix: ".local/share/hel/workspaces"}
						runtime := core.TargetRuntimeSettingsFromTemplate(old)
						session.TargetRuntime = &runtime
					}
					if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
						t.Fatal(err)
					}
					child := runtimeTestSession("22222222222222222222222222222222", workspace.ID, core.SessionStateRunning)
					child.TargetTemplateID = "childwin"
					child.Target = core.TargetLocatorSshBare{Host: "child.test", Workspace: `.local\share\hel\workspaces\` + child.ID}
					childRuntime := core.TargetRuntimeSettingsFromTemplate(config.Targets["childwin"])
					child.TargetRuntime = &childRuntime
					resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, session.ID), true)
					if !replay {
						session.State = core.SessionStateStartupCleanup
						if err := store.SaveLifecycleSession(&session); err != nil {
							t.Fatal(err)
						}
					}
					intents, err := store.LoadSessionCreateIntents()
					if err != nil || (replay && len(intents) != 1) || (!replay && len(intents) != 0) {
						t.Fatalf("intents=%+v err=%v", intents, err)
					}
					state := testRuntimeStateLoadingTheStore(t)
					ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
					defer cancel()
					// Startup create recovery runs in the background and writes
					// under root during rollback. Cancel it, release any test
					// hook or fake command holding it, and wait for it before
					// t.TempDir removal, which runs after cleanup functions.
					recoveryCtx, cancelRecovery := context.WithCancel(ctx)
					t.Cleanup(func() {
						cancelRecovery()
						for _, name := range []string{
							"allow",
							hook + ".continue",
							"windows_create_settle_before_admission.continue",
						} {
							_ = os.WriteFile(filepath.Join(root, name), nil, 0o600)
						}
						waitCtx, waitCancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer waitCancel()
						if err := state.joinStartupCreateRecovery(waitCtx); err != nil {
							t.Error("startup create recovery did not settle during cleanup:", err)
						}
					})
					defer cancelRecovery()
					retryDone := make(chan error, 1)
					var startup *core.UpgradeWork
					if replay {
						startup, err = core.UpgradeStartupRecovery()
						if err != nil {
							t.Fatal(err)
						}
						defer startup.Release()
						if _, err := state.recoverCreatesUsing(recoveryCtx, recoveryCtx, intents, state.startCreateLifecycle); err != nil {
							t.Fatal(err)
						}
						if _, err := os.Stat(filepath.Join(root, "uploads")); !os.IsNotExist(err) {
							t.Fatalf("startup waited for publication: %v", err)
						}
						startup.Release()
					} else {
						go func() {
							started, err := state.startResumeSession(ctx, resumeRequest(session.ID, workspace.ID, "codex", "winbox"), NewLifecycleControl())
							if err == nil {
								_, err = waitStartedLifecycle(ctx, started)
							}
							retryDone <- err
						}()
					}
					if !replay && oldHost {
						select {
						case err := <-retryDone:
							if err == nil || !strings.Contains(err.Error(), "Destroy the session and create it again") {
								t.Fatalf("repointed retry: %v", err)
							}
						case <-ctx.Done():
							t.Fatal("repointed retry did not refuse")
						}
						if _, err := os.Stat(filepath.Join(root, "commands")); !os.IsNotExist(err) {
							t.Fatalf("repointed retry contacted a host: %v", err)
						}
						return
					}
					if failedPreparation {
						if err := os.WriteFile(filepath.Join(root, "allow"), nil, 0600); err != nil {
							t.Fatal(err)
						}
						pollDaemonTest(t, daemonTestWait, "failed startup settlement", func() bool {
							record, err := store.ReadDurableSessionRecord(session.ID)
							return err == nil && record != nil && store.FailedFirstLaunch(record, false, nil)
						})
						if err := os.WriteFile(filepath.Join(root, "restored"), nil, 0600); err != nil {
							t.Fatal(err)
						}
						go func() {
							started, err := state.startResumeSession(ctx, resumeRequest(session.ID, workspace.ID, "codex", "winbox"), NewLifecycleControl())
							if err == nil {
								_, err = waitStartedLifecycle(ctx, started)
							}
							retryDone <- err
						}()
						select {
						case err := <-retryDone:
							if err == nil || !strings.Contains(err.Error(), "Destroy the session and create it again") {
								t.Fatalf("repointed retry after startup failure: %v", err)
							}
						case <-ctx.Done():
							t.Fatal("repointed retry did not refuse")
						}
						return
					}
					pollDaemonTest(t, daemonTestWait, "Windows upload started", func() bool {
						_, err := os.Stat(filepath.Join(root, "uploads"))
						return err == nil
					})
					if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
						t.Fatalf("publication held admission: %v", labels)
					}
					if err := os.WriteFile(filepath.Join(root, "allow"), nil, 0600); err != nil {
						t.Fatal(err)
					}
					if destroyRace {
						if matches, err := matchesCreateIntent(session.ID, intents[0].OperationID); err != nil || !matches {
							t.Fatalf("expected create intent: %v, %v", matches, err)
						}
						if matches, err := matchesCreateIntent(session.ID, "another-operation"); err != nil || matches {
							t.Fatalf("different create intent matched: %v, %v", matches, err)
						}
						pollDaemonTest(t, daemonTestWait, "replay before admission", func() bool {
							_, err := os.Stat(filepath.Join(root, "windows_create_replay_before_admission.reached"))
							return err == nil
						})
						destroy, err := state.startOrJoinLifecycle(ctx, session.ID, lifecycleKindForceDestroy,
							func(_ context.Context, _ *RuntimeState, id string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
								loaded, err := controller.ControllerLoad()
								if err != nil {
									return nil, err
								}
								loaded.SettleFailedDestroy(id)
								return nil, errors.New("destroy failed during fixture")
							})
						if err != nil {
							t.Fatal(err)
						}
						_, err = runtimeStateWaitLifecycleResult(ctx, destroy)
						destroy.Close()
						if err == nil {
							t.Fatal("destroy unexpectedly succeeded")
						}
						before, err := store.ReadDurableSessionRecord(session.ID)
						if err != nil || before == nil || before.State != core.SessionStateError || before.FailureKind() != core.SessionFailureDestruction {
							t.Fatalf("failed destroy settlement: %+v, %v", before, err)
						}
						if present, err := store.HasSessionCreateIntent(session.ID); err != nil || present {
							t.Fatalf("create intent after destroy: %v, %v", present, err)
						}
						commandsBefore, err := os.ReadFile(filepath.Join(root, "commands"))
						if err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(root, "windows_create_replay_before_admission.continue"), nil, 0600); err != nil {
							t.Fatal(err)
						}
						pollDaemonTest(t, daemonTestWait, "stale replay finishes", func() bool {
							return withOwner(state, func(owner *runtimeStateOwner) bool {
								active := owner.lifecycle[session.ID]
								return active != nil && active.kind == lifecycleKindCreate && !active.isRunning()
							})
						})
						after, err := store.ReadDurableSessionRecord(session.ID)
						if err != nil || after == nil || after.State != core.SessionStateError || after.FailureKind() != core.SessionFailureDestruction || after.LastError == nil || before.LastError == nil || *after.LastError != *before.LastError || !reflect.DeepEqual(after.Target, before.Target) {
							t.Fatalf("stale replay changed failed destroy: before=%+v after=%+v err=%v", before, after, err)
						}
						commandsAfter, err := os.ReadFile(filepath.Join(root, "commands"))
						if err != nil || string(commandsAfter) != string(commandsBefore) {
							t.Fatalf("stale replay contacted host: before=%s after=%s err=%v", commandsBefore, commandsAfter, err)
						}
						return
					}
					var failed *core.SessionRecord
					if !replay && repointed {
						failed, err = store.ReadFailedLaunchRecord(session.ID)
						if err != nil || failed == nil {
							t.Fatalf("failed launch before retry admission: %+v, %v", failed, err)
						}
					}
					expectedHost := "new"
					if repointed {
						pollDaemonTest(t, 10*time.Second, "prepared destination", func() bool {
							_, err := os.Stat(filepath.Join(root, hook+".reached"))
							return err == nil
						})
						config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "next.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
						if err := config.Save(); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(root, hook+".continue"), nil, 0600); err != nil {
							t.Fatal(err)
						}
						expectedHost = "next"
					}
					if !replay && repointed {
						select {
						case err := <-retryDone:
							if refusal, ok := core.RefusalOf(err); !ok || !strings.Contains(refusal.Message(), "Target access settings changed before provisioning") {
								t.Errorf("expected target access refusal, got %v", err)
							}
							record, err := store.ReadFailedLaunchRecord(session.ID)
							if err != nil || !reflect.DeepEqual(record, failed) {
								t.Fatalf("retry changed failed launch: got %+v, %v, want %+v", record, err, failed)
							}
						case <-ctx.Done():
							t.Fatal("repointed retry did not refuse")
						}
						data, _ := os.ReadFile(filepath.Join(root, "commands"))
						if strings.Contains(string(data), "next.test") {
							t.Fatalf("repointed retry contacted new host: %s", data)
						}
						return
					}
					if replay && repointed {
						pollDaemonTest(t, 10*time.Second, "changed destination settled", func() bool {
							record, err := store.ReadDurableSessionRecord(session.ID)
							return err == nil && record != nil && store.FailedFirstLaunch(record, false, nil)
						})
						data, _ := os.ReadFile(filepath.Join(root, "uploads"))
						if strings.Contains(string(data), "next\n") {
							t.Fatalf("changed destination was prepared again: %q", data)
						}
						return
					}
					if oldHost || repointed {
						pollDaemonTest(t, 10*time.Second, "changed access settings refusal", func() bool {
							record, err := store.ReadDurableSessionRecord(session.ID)
							return err == nil && record != nil && record.State == core.SessionStateError && record.LastError != nil
						})
						record, err := store.ReadDurableSessionRecord(session.ID)
						if err != nil || !strings.Contains(*record.LastError, "Target access settings changed before provisioning") || !strings.Contains(*record.LastError, "Destroy the session and create it again") {
							t.Fatalf("changed target guidance: %+v, %v", record, err)
						}
						if !replay || failedPreparation {
							select {
							case err := <-retryDone:
								if err == nil {
									t.Fatal("changed target retry unexpectedly succeeded")
								}
							case <-ctx.Done():
								t.Fatal("retry did not finish")
							}
						}
						return
					}
					pollDaemonTest(t, 10*time.Second, "reserved Windows destination cleaned up", func() bool {
						data, _ := os.ReadFile(filepath.Join(root, "cleanups"))
						return strings.Contains(string(data), expectedHost+"\n")
					})
					data, err := os.ReadFile(filepath.Join(root, "uploads"))
					if err != nil || !strings.Contains(string(data), expectedHost+"\n") {
						t.Fatalf("destination was not prepared: %q, %v", data, err)
					}
					if !replay || failedPreparation {
						select {
						case err := <-retryDone:
							if err == nil || !strings.Contains(err.Error(), "#1791") {
								t.Fatalf("retry result = %v", err)
							}
						case <-ctx.Done():
							t.Fatal("retry did not finish after cleanup")
						}
					}
					if err := state.ForceDestroySession(ctx, child.ID, controller.BranchDispositionKeep); err != nil {
						t.Fatalf("unrelated configured child could not be recovered: %v", err)
					}
					remaining, err := store.LoadSessionRecord(child.ID)
					if err != nil || remaining != nil {
						t.Fatalf("child after destroy = %+v, %v", remaining, err)
					}
				})
			}
		}
	}
}

func TestWindowsRetryValidatesBeforeHostAndRefusesUnpreparedDestination(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "ssh-called")
	uploaded := filepath.Join(root, "upload-called")
	t.Setenv("MJ_TEST_RETRY_SSH", marker)
	t.Setenv("MJ_TEST_RETRY_UPLOAD", uploaded)
	t.Setenv("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// The empty pin is filled at preparation, so the upload is what fails.
	ssh := `#!/bin/sh
printf called > "$MJ_TEST_RETRY_SSH"
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *tar.exe*) cat >/dev/null; : > "$MJ_TEST_RETRY_UPLOAD"; exit 1;;
 *--hel-run*) printf 'hel-run-missing\r\n'; exit 1;;
 *) printf 'AMD64\n';;
esac
`
	core.InstallScriptOnlyFake(bin, "ssh", ssh)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{}})
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "profile"))
	config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "new.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Windows retry validation")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("11111111111111111111111111111111", workspace.ID, core.SessionStateStartupCleanup)
	session.TargetTemplateID = "winbox"
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	request := resumeRequest(session.ID, workspace.ID, "codex", "different")
	if _, err := state.startResumeSession(t.Context(), request, NewLifecycleControl()); err == nil || !strings.Contains(err.Error(), "stored launch request") {
		t.Fatalf("changed request: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("invalid retry contacted host: %v", err)
	}
	request.TargetTemplateID = "winbox"
	if _, err := state.startResumeSession(t.Context(), request, NewLifecycleControl()); err == nil || !strings.Contains(err.Error(), "prepare Windows launch destination") {
		t.Fatalf("failed preparation: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("valid retry did not inspect destination: %v", err)
	}
	if _, err := os.Stat(uploaded); err != nil {
		t.Fatalf("preparation did not reach the upload: %v", err)
	}
	current, err := store.LoadSessionRecord(session.ID)
	if err != nil || current == nil || current.State != core.SessionStateStartupCleanup || current.Target != nil {
		t.Fatalf("retry reserved despite failed preparation: %+v, %v", current, err)
	}
}

func TestFreshWindowsCreatePreparesRepointedDestinationBeforeRegistration(t *testing.T) {
	freshWindowsCreateRepointedDestination(t, "unchanged")
}

func TestFreshWindowsCreateUsesChangedProfileWithPreparedTarget(t *testing.T) {
	freshWindowsCreateRepointedDestination(t, "changed")
}

func TestFreshWindowsCreateUsesRemovedProfileWithPreparedTarget(t *testing.T) {
	freshWindowsCreateRepointedDestination(t, "removed")
}

func freshWindowsCreateRepointedDestination(t *testing.T, profileChange string) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MJ_TEST_CREATE_HOSTS", root)
	core.EnableTestHooks()
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK", "fresh_create_before_controller_load")
	t.Setenv("MJ_TEST_HOOK_DIR", root)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in *old.test*) host=old;; *new.test*) host=new;; *) host=other;; esac
printf '%s\n' "$*" >> "$MJ_TEST_CREATE_HOSTS/commands"
if [ "$host" = new ] && [ -e "$MJ_TEST_CREATE_HOSTS/observe-provision" ] && [ ! -e "$MJ_TEST_CREATE_HOSTS/allow-provision" ]; then
  : > "$MJ_TEST_CREATE_HOSTS/provision-observed"
  ` + core.TestShellGate(t, `"$MJ_TEST_CREATE_HOSTS/allow-provision"`) + `
fi
case "$*" in
 *windows-git*)
   [ -e "$MJ_TEST_CREATE_HOSTS/published-$host" ] || { printf 'hel-run-missing\r\n'; exit 1; }
   for last do :; done
   encoded=$(printf '%s' "${last##* }" | tr -d '"' | tr '_-' '/+')
   case $((${#encoded} % 4)) in 2) encoded="$encoded==";; 3) encoded="$encoded=";; esac
   decoded=$(printf '%s' "$encoded" | base64 -d 2>/dev/null || printf '%s' "$encoded" | base64 -D)
   status=0
   case "$decoded" in
     *--show-toplevel*) printf 'C:\\checkout\n';;
     *--git-common-dir*) printf 'C:\\checkout\\.git\n';;
     *--show-current*) printf 'main\n';;
     *get-url*) printf 'https://example.test/project.git\n';;
     *'"remote"'*) printf 'origin\n';;
     *'"config"'*) status=1;;
   esac
   printf 'hel-run-start\n\nhel-run-exit: %d\n' "$status" >&2
   exit "$status";;
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *get-url*) printf 'https://example.test/project.git\n'; exit 0;;
 *'"remote"'*) printf 'origin\n'; exit 0;;
 *'"config"'*) exit 1;;
 *tar.exe*) cat >/dev/null; : > "$MJ_TEST_CREATE_HOSTS/upload-$host"; if [ "$host" = old ]; then ` + core.TestShellGate(t, `"$MJ_TEST_CREATE_HOSTS/allow"`) + `
 fi; exit 0;;
 *windows-store*publish*) : > "$MJ_TEST_CREATE_HOSTS/published-$host"; exit 0;;
 *--hel-run*) [ -e "$MJ_TEST_CREATE_HOSTS/published-$host" ] || { printf 'hel-run-missing\r\n'; exit 1; }; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
 *) exit 0;;
esac
`
	core.InstallScriptOnlyFake(bin, "ssh", script)
	source := filepath.Join(root, "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	config := core.DefaultConfig()
	config.Profiles["codex"] = loggedInCodexProfile(t, filepath.Join(root, "profile"))
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "old.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	config.Targets["winbox"] = template
	remote := "https://example.test/project.git"
	config.Bundles["project"] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Github: &remote, Destination: "app"}}}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("fresh Windows create " + profileChange)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := parityRuntimeState(t, loaded)
	if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context())) {
		t.Fatal("catalog already set")
	}
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	project := `C:\checkout`
	request := client.CreateSessionRequest{WorkspaceID: workspace.ID, ProfileID: "codex", BundleID: core.RawProjectContextID(project), ProjectDirectory: &project, TargetTemplateID: "winbox", Subagents: &policy, AdditionalMounts: []core.AdditionalMount{}, Title: "fresh Windows create"}
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	defer publisher.Drop()
	control := NewLifecycleControl()
	type createResult struct {
		registered client.RegisteredSession
		err        error
	}
	result := make(chan createResult, 1)
	var registeredID string
	var received bool
	t.Cleanup(func() {
		control.RequestCancel("test cleanup")
		_ = os.WriteFile(filepath.Join(root, "allow"), nil, 0600)
		_ = os.WriteFile(filepath.Join(root, "allow-provision"), nil, 0600)
		_ = os.WriteFile(filepath.Join(root, "fresh_create_before_controller_load.continue"), nil, 0600)
		ctx, cancel := context.WithTimeout(context.Background(), daemonTestWait)
		defer cancel()
		if !received {
			select {
			case got := <-result:
				registeredID = got.registered.Session.ID
			case <-ctx.Done():
				t.Error("create did not stop during cleanup")
				return
			}
		}
		for registeredID != "" && withOwner(state, func(owner *runtimeStateOwner) bool {
			active := owner.lifecycle[registeredID]
			return active != nil && active.isRunning()
		}) {
			select {
			case <-ctx.Done():
				t.Error("create lifecycle did not stop during cleanup")
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	})
	go func() {
		registered, _, _, err := state.StartCreateSessionControlled(t.Context(), request, control, publication, nil, false, core.ContainerSizeOverride{}, false)
		result <- createResult{registered, err}
	}()
	pollDaemonTest(t, daemonTestWait, "old host upload", func() bool { _, err := os.Stat(filepath.Join(root, "upload-old")); return err == nil })
	template.SSH.Host = "new.test"
	config.Targets["winbox"] = template
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "allow"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-result:
		received = true
		registeredID = got.registered.Session.ID
		if got.err != nil {
			commands, _ := os.ReadFile(filepath.Join(root, "commands"))
			t.Fatalf("%v; commands: %s", got.err, commands)
		}
		if _, err := os.Stat(filepath.Join(root, "published-new")); err != nil {
			t.Fatalf("new host not prepared: %v", err)
		}
		if got.registered.Session.TargetRuntime == nil {
			t.Fatal("missing recorded target runtime")
		}
		ssh, ok := got.registered.Session.TargetRuntime.Connection.(core.TargetConnectionSsh)
		if !ok || ssh.SSH.Host != "new.test" {
			t.Fatalf("registered connection = %+v", got.registered.Session.TargetRuntime.Connection)
		}
		pollDaemonTest(t, daemonTestWait, "create controller load", func() bool {
			_, err := os.Stat(filepath.Join(root, "fresh_create_before_controller_load.reached"))
			return err == nil
		})
		template.SSH.Host = "third.test"
		config.Targets["winbox"] = template
		switch profileChange {
		case "removed":
			delete(config.Profiles, "codex")
		case "changed":
			profile := config.Profiles["codex"]
			model := "new-review-model"
			profile.GuardianReviewModel = &model
			config.Profiles["codex"] = profile
		}
		if err := config.Save(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "commands"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "observe-provision"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "fresh_create_before_controller_load.continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if !publisher.Send(async.Result[struct{}]{}) {
			t.Fatal("publication was not accepted")
		}
		if profileChange != "unchanged" {
			pollDaemonTest(t, daemonTestWait, "current profile checked", func() bool {
				record, err := store.ReadDurableSessionRecord(got.registered.Session.ID)
				_, contacted := os.Stat(filepath.Join(root, "provision-observed"))
				return contacted == nil || (err == nil && record != nil && record.State == core.SessionStateError)
			})
			record, err := store.ReadDurableSessionRecord(got.registered.Session.ID)
			want := "harness profile disappeared before provisioning"
			if profileChange == "changed" {
				want = "guardian_review_model"
			}
			if err != nil || record == nil || record.State != core.SessionStateError || record.LastError == nil || !strings.Contains(*record.LastError, want) {
				t.Fatalf("current profile was not used: %+v, %v", record, err)
			}
			return
		}
		pollDaemonTest(t, daemonTestWait, "registered host provisioning", func() bool {
			_, err := os.Stat(filepath.Join(root, "provision-observed"))
			return err == nil
		})
		record, err := store.ReadDurableSessionRecord(got.registered.Session.ID)
		if err != nil || record == nil || record.State != core.SessionStateProvisioning {
			t.Fatalf("registered host contact was not provisioning: %+v, %v", record, err)
		}
		if err := os.WriteFile(filepath.Join(root, "allow-provision"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		commands, _ := os.ReadFile(filepath.Join(root, "commands"))
		if strings.Contains(string(commands), "third.test") {
			t.Fatalf("provisioning contacted repointed host: %s", commands)
		}
		control.RequestCancel("test complete")
		ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
		defer cancel()
		state.waitCreateOutcome(ctx, got.registered.Session.ID)
	case <-time.After(daemonTestWait):
		t.Fatal("create did not register")
	}
}

// Hard-won: #2063: the preparation's Join returns before the killed
// subprocess is reaped, so waiting only for the slot leaked `sleep 60`.
func TestWindowsStartupCleanupPreparationStopsOnDaemonShutdown(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MJ_TEST_CLEANUP_SHUTDOWN", root)
	script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$*" in
 *PROCESSOR_ARCHITECTURE*) printf 'AMD64\n'; exit 0;;
 *tar.exe*) cat >/dev/null; echo $$ > "$MJ_TEST_CLEANUP_SHUTDOWN/upload-pid.tmp"; mv "$MJ_TEST_CLEANUP_SHUTDOWN/upload-pid.tmp" "$MJ_TEST_CLEANUP_SHUTDOWN/upload-pid"; : > "$MJ_TEST_CLEANUP_SHUTDOWN/upload-started"; exec sleep 60;;
 *--hel-run*) printf 'hel-run-missing\r\n'; exit 1;;
 *) exit 0;;
esac
`
	core.InstallScriptOnlyFake(bin, "ssh", script)
	source := filepath.Join(root, "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	workspace, err := store.CreateWorkspace("shutdown cleanup")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("shutdown-cleanup", workspace.ID, core.SessionStateStartupCleanup)
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\shutdown-cleanup`}
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &runtime
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	shutdown, cancelShutdown := context.WithCancel(t.Context())
	defer cancelShutdown()
	state.resumeStartupCleanups(t.Context(), shutdown, true)
	pollDaemonTest(t, daemonTestWait, "cleanup upload", func() bool {
		_, err := os.Stat(filepath.Join(root, "upload-started"))
		return err == nil
	})
	cancelShutdown()
	pollDaemonTest(t, daemonTestWait, "cancelled cleanup preparation released", func() bool {
		attempt, refusal := state.sessionGate().TryStart(session.ID, core.BackgroundWorkWorkerPreparation)
		if refusal != nil {
			return false
		}
		attempt.Release()
		return true
	})
	// Releasing the slot only starts the executor's kill; wait until the
	// fake upload subprocess is actually gone so it cannot outlive the test.
	pidText, err := os.ReadFile(filepath.Join(root, "upload-pid"))
	if err != nil {
		t.Fatal(err)
	}
	uploadPID, err := strconv.Atoi(strings.TrimSpace(string(pidText)))
	if err != nil {
		t.Fatal(err)
	}
	pollDaemonTest(t, daemonTestWait, "cancelled cleanup subprocess exited", func() bool {
		return errors.Is(syscall.Kill(uploadPID, 0), syscall.ESRCH)
	})
	if admitted := withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle[session.ID] != nil }); admitted {
		t.Fatal("cleanup lifecycle was admitted after shutdown")
	}
	record, err := store.ReadDurableSessionRecord(session.ID)
	if err != nil || record == nil || record.State != core.SessionStateStartupCleanup {
		t.Fatalf("cleanup admitted after shutdown: %+v, %v", record, err)
	}
}

func TestFreshCreateRepointedDuringCapacity(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		windows bool
		missing int
		// container repoints a prepared Windows target to a container, before
		// admission reads the configuration.
		container            bool
		unreachable, managed bool
	}{
		{name: "posix-to-posix"},
		{name: "posix-to-windows", windows: true},
		{name: "windows-helper-evicted", windows: true, missing: 1},
		{name: "windows-helper-evicted-twice", windows: true, missing: 2},
		{name: "windows-to-container", container: true},
		{name: "unreachable-to-bare", unreachable: true},
		{name: "container-to-bare-managed", managed: true},
	} {
		name, windows := scenario.name, scenario.windows
		t.Run(name, func(t *testing.T) {
			if !isolatedTestStore(t, daemonTestsModule) {
				return
			}
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			if err := os.MkdirAll(bin, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("MJ_TEST_CREATE_HOSTS", root)
			t.Setenv("MJ_TEST_CREATE_MISSING_GIT", fmt.Sprint(scenario.missing))
			core.EnableTestHooks()
			t.Setenv("MJ_CHAOS_ISOLATED", "1")
			hook := "fresh_create_after_capacity"
			// An incompatible old target can fail project preparation before it reaches capacity.
			if scenario.container || scenario.unreachable || windows || scenario.managed {
				hook = "fresh_create_before_capacity"
			}
			t.Setenv("MJ_TEST_HOOK", hook)
			t.Setenv("MJ_TEST_HOOK_DIR", root)
			windowsHost := ""
			if scenario.container {
				windowsHost = "old.test"
			} else if windows {
				windowsHost = "new.test"
			}
			t.Setenv("MJ_TEST_WINDOWS_HOST", windowsHost)
			script := `#!/bin/sh
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
printf '%s\n' "$*" >> "$MJ_TEST_CREATE_HOSTS/commands"
if [ -e "$MJ_TEST_CREATE_HOSTS/observe-provision" ] && [ ! -e "$MJ_TEST_CREATE_HOSTS/allow-provision" ]; then
  : > "$MJ_TEST_CREATE_HOSTS/provision-observed"
  ` + core.TestShellGate(t, `"$MJ_TEST_CREATE_HOSTS/allow-provision"`) + `
fi
case "$*" in
 *windows-git*)
   missed=0
   [ ! -e "$MJ_TEST_CREATE_HOSTS/git-missed" ] || missed=$(cat "$MJ_TEST_CREATE_HOSTS/git-missed")
   if [ "$missed" -lt "$MJ_TEST_CREATE_MISSING_GIT" ]; then
      echo $((missed+1)) > "$MJ_TEST_CREATE_HOSTS/git-missed"
      rm -f "$MJ_TEST_CREATE_HOSTS/published-new"
      printf 'hel-run-missing\r\n'; exit 1
   fi
   [ -e "$MJ_TEST_CREATE_HOSTS/published-new" ] || { printf 'hel-run-missing\r\n'; exit 1; }
   for last do :; done
   encoded=$(printf '%s' "${last##* }" | tr -d '"' | tr '_-' '/+')
   case $((${#encoded} % 4)) in 2) encoded="$encoded==";; 3) encoded="$encoded=";; esac
   decoded=$(printf '%s' "$encoded" | base64 -d 2>/dev/null || printf '%s' "$encoded" | base64 -D)
   status=0
   case "$decoded" in
     *--show-toplevel*) printf 'C:\\checkout\n';;
     *--git-common-dir*) printf 'C:\\checkout\\.git\n';;
     *--show-current*) printf 'main\n';;
     *get-url*) printf 'https://example.test/project.git\n';;
     *'"remote"'*) printf 'origin\n';;
     *'"config"'*) status=1;;
   esac
   printf 'hel-run-start\n\nhel-run-exit: %d\n' "$status" >&2
   exit "$status";;
 *PROCESSOR_ARCHITECTURE*)
   case " $* " in
     *" $MJ_TEST_WINDOWS_HOST "*) printf 'AMD64\n';;
     *) touch "$MJ_TEST_CREATE_HOSTS/unexpected-cmd"; echo '%PROCESSOR_ARCHITECTURE%';;
   esac
   exit 0;;
 *uname*-sm*)
   case " $* " in *" $MJ_TEST_WINDOWS_HOST "*) exit 1;; esac
   echo 'Linux x86_64'; exit 0;;
 *tar.exe*) cat >/dev/null; exit 0;;
 *windows-store*publish*) : > "$MJ_TEST_CREATE_HOSTS/published-new"; exit 0;;
 *--hel-run*) [ -e "$MJ_TEST_CREATE_HOSTS/published-new" ] || { printf 'hel-run-missing\r\n'; exit 1; }; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
 *--show-toplevel*) printf '/checkout\n'; exit 0;;
 *--git-common-dir*) printf '/checkout/.git\n'; exit 0;;
 *get-url*) printf 'https://example.test/project.git\n'; exit 0;;
 *"'remote'"*) printf 'origin\n'; exit 0;;
 *"'config'"*) exit 1;;
 *) exit 0;;
esac
`
			core.InstallScriptOnlyFake(bin, "ssh", script)
			source := filepath.Join(root, "hel.exe")
			if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
				t.Fatal(err)
			}
			workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
				{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
			}})
			config := core.DefaultConfig()
			config.Profiles["codex"] = loggedInCodexProfile(t, filepath.Join(root, "profile"))
			template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "old.test", Os: core.SshHostOsPosix}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
			if scenario.container {
				template.SSH.Os = core.SshHostOsWindows
				github := "https://github.com/example/app.git"
				config.Bundles["app"] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}}}
			}
			config.Targets["box"] = template
			if scenario.unreachable {
				// A hard limit refuses admission without a capacity reading for the old host.
				config.Targets["box"] = core.TargetTemplateSshPodman{SSH: template.SSH, ContainerTemplate: core.ContainerTemplate{Image: "old", MemoryHardLimit: ptrTo(true)}}
			} else if scenario.managed {
				config.Targets["box"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "old"}}
			}
			if err := config.Save(); err != nil {
				t.Fatal(err)
			}
			workspace, err := store.CreateWorkspace("repoint during capacity")
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := controller.ControllerLoad()
			if err != nil {
				t.Fatal(err)
			}
			state := parityRuntimeState(t, loaded)
			if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context())) {
				t.Fatal("catalog already set")
			}
			policy := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
			project := "/checkout"
			if windows {
				project = `C:\checkout`
			}
			request := client.CreateSessionRequest{WorkspaceID: workspace.ID, ProfileID: "codex", BundleID: core.RawProjectContextID(project), ProjectDirectory: &project, TargetTemplateID: "box", Subagents: &policy, AdditionalMounts: []core.AdditionalMount{}, Title: name}
			if scenario.managed {
				request.CreateManagedWorktree = ptrTo(true)
			}
			if scenario.container {
				request.BundleID, request.ProjectDirectory = "app", nil
			}
			publisher, publication := async.NewOneshot[async.Result[struct{}]]()
			defer publisher.Drop()
			control := NewLifecycleControl()
			type createResult struct {
				registered client.RegisteredSession
				err        error
			}
			result := make(chan createResult, 1)
			finished := make(chan struct{})
			// However the test ends, the create and the commands it runs end
			// before the directories they use are removed.
			t.Cleanup(func() {
				control.RequestCancel("test cleanup")
				for _, name := range []string{"allow-provision", hook + ".continue"} {
					_ = os.WriteFile(filepath.Join(root, name), nil, 0600)
				}
				ctx, cancel := context.WithTimeout(context.Background(), daemonTestWait)
				defer cancel()
				select {
				case <-finished:
				case <-ctx.Done():
					t.Error("create did not stop during cleanup")
					return
				}
				if err := state.cancelAndWaitLifecycles(ctx); err != nil {
					t.Errorf("stop the create lifecycle: %v", err)
				}
				if _, err := os.Stat(filepath.Join(root, "unexpected-cmd")); !os.IsNotExist(err) {
					t.Error("unexpected cmd probe on a POSIX destination")
				}
			})
			go func() {
				defer close(finished)
				registered, _, _, err := state.StartCreateSessionControlled(t.Context(), request, control, publication, nil, false, core.ContainerSizeOverride{}, false)
				result <- createResult{registered, err}
			}()
			pollDaemonTest(t, daemonTestWait, "capacity admission", func() bool {
				_, err := os.Stat(filepath.Join(root, hook+".reached"))
				return err == nil
			})
			template.SSH.Host = "new.test"
			if windows {
				template.SSH.Os = core.SshHostOsWindows
			}
			config.Targets["box"] = template
			if scenario.container {
				config.Targets["box"] = core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "unused-test-image"}}
			}
			if err := config.Save(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, hook+".continue"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-result:
				if scenario.missing == 2 {
					if !errors.Is(got.err, workerstaging.ErrWindowsWorkerNeedsPreparation) {
						t.Fatalf("second miss should return retryable error: %v", got.err)
					}
					commands, err := os.ReadFile(filepath.Join(root, "commands"))
					if err != nil || strings.Count(string(commands), `"publish"`) != 2 {
						t.Fatalf("unexpected retry after second miss: %v, %s", err, commands)
					}
					return
				}
				if got.err != nil {
					commands, _ := os.ReadFile(filepath.Join(root, "commands"))
					t.Fatalf("registration: %v; commands: %s", got.err, commands)
				}
				if windows {
					if _, err := os.Stat(filepath.Join(root, "published-new")); err != nil {
						t.Fatalf("Windows target not prepared before registration: %v", err)
					}
				}
				if scenario.missing == 1 {
					commands, err := os.ReadFile(filepath.Join(root, "commands"))
					if err != nil || strings.Count(string(commands), `"publish"`) != 2 {
						t.Fatalf("helper should be published twice after eviction: %v, %s", err, commands)
					}
				}
				if scenario.container {
					want := container(core.BaselineContainerCpus, core.BaselineContainerMemoryBytes)
					if got.registered.Session.ResourceAllocation != want {
						t.Fatalf("container size = %#v, want %#v", got.registered.Session.ResourceAllocation, want)
					}
					control.RequestCancel("test complete")
					publisher.Drop()
					ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
					defer cancel()
					state.waitCreateOutcome(ctx, got.registered.Session.ID)
					return
				}
				if got.registered.Session.TargetRuntime == nil {
					t.Fatal("missing registered target runtime")
				}
				connection, ok := got.registered.Session.TargetRuntime.Connection.(core.TargetConnectionSsh)
				if !ok || connection.SSH.Host != "new.test" || connection.SSH.Os != template.SSH.Os {
					t.Fatalf("registered connection = %+v", got.registered.Session.TargetRuntime.Connection)
				}
				if !windows {
					if err := os.WriteFile(filepath.Join(root, "commands"), nil, 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(root, "observe-provision"), nil, 0600); err != nil {
						t.Fatal(err)
					}
					if !publisher.Send(async.Result[struct{}]{}) {
						t.Fatal("publication not accepted")
					}
					pollDaemonTest(t, daemonTestWait, "new host provisioning", func() bool {
						_, err := os.Stat(filepath.Join(root, "provision-observed"))
						return err == nil
					})
					commands, _ := os.ReadFile(filepath.Join(root, "commands"))
					record, err := store.ReadDurableSessionRecord(got.registered.Session.ID)
					if err != nil || record == nil || record.State != core.SessionStateProvisioning || !strings.Contains(string(commands), "new.test") {
						t.Fatalf("new host not contacted during provisioning: record=%+v commands=%s err=%v", record, commands, err)
					}
					if err := os.WriteFile(filepath.Join(root, "allow-provision"), nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
				control.RequestCancel("test complete")
				publisher.Drop()
				ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
				defer cancel()
				state.waitCreateOutcome(ctx, got.registered.Session.ID)
			case <-time.After(daemonTestWait):
				t.Fatal("create did not register")
			}
		})
	}
}

func TestRetryPosixRepointAfterCapacity(t *testing.T) { recoveringCreateFreshConfig(t, false, false) }
func TestRetryPosixRemovedProfileAfterCapacity(t *testing.T) {
	recoveringCreateFreshConfig(t, false, true)
}
func TestReplayPosixRepointBeforeAdmission(t *testing.T) { recoveringCreateFreshConfig(t, true, false) }
func TestReplayPosixRemovedProfileBeforeAdmission(t *testing.T) {
	recoveringCreateFreshConfig(t, true, true)
}

func recoveringCreateFreshConfig(t *testing.T, replay, removeProfile bool) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	root := t.TempDir()
	core.EnableTestHooks()
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	hook := "failed_create_retry_after_capacity"
	if replay {
		hook = "windows_create_replay_before_admission"
	}
	t.Setenv("MJ_TEST_HOOK", hook)
	t.Setenv("MJ_TEST_HOOK_DIR", root)
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "profile"))
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "old.test", Os: core.SshHostOsPosix}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	config.Targets["box"] = template
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("recovering fresh configuration")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("11111111111111111111111111111111", workspace.ID, core.SessionStateProvisioning)
	session.TargetTemplateID = "box"
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &runtime
	if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	intents, err := store.LoadSessionCreateIntents()
	if err != nil || len(intents) != 1 {
		t.Fatalf("create intent: %+v, %v", intents, err)
	}
	var failed *core.SessionRecord
	if !replay {
		core.InstallScriptOnlyFake(root, "ssh", "#!/bin/sh\nexit 1\n")
		t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
		session.Target = core.TargetLocatorSshBare{Host: template.SSH.Host, Workspace: template.WorkspacePrefix + "/" + session.ID}
		session.State = core.SessionStateStartupCleanup
		if err := store.SaveLifecycleSession(&session); err != nil {
			t.Fatal(err)
		}
		failed, err = store.ReadFailedLaunchRecord(session.ID)
		if err != nil || failed == nil || failed.Target == nil {
			t.Fatalf("failed launch fixture: %+v, %v", failed, err)
		}
	}
	state := testRuntimeStateLoadingTheStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), daemonTestWait)
	control := NewLifecycleControl()
	done := make(chan error, 1)
	t.Cleanup(func() {
		control.RequestCancel("test cleanup")
		_ = os.WriteFile(filepath.Join(root, hook+".continue"), nil, 0600)
		cancel()
	})
	go func() {
		if replay {
			done <- state.startCreateLifecycle(ctx, session.ID, control, createInputs{}, &intents[0].OperationID)
			return
		}
		started, err := state.startResumeSession(ctx, resumeRequest(session.ID, workspace.ID, "codex", "box"), control)
		if err == nil {
			_, err = waitStartedLifecycle(ctx, started)
		}
		done <- err
	}()
	pollDaemonTest(t, daemonTestWait, "recovery configuration checkpoint", func() bool {
		_, err := os.Stat(filepath.Join(root, hook+".reached"))
		return err == nil
	})
	if removeProfile {
		delete(config.Profiles, "codex")
	} else {
		if !replay {
			// Changed access must take precedence over a missing worker.
			t.Setenv("MJ_WORKER_BINARY", filepath.Join(root, "missing-worker"))
		}
		template.SSH.Host = "new.test"
		config.Targets["box"] = template
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, hook+".continue"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case startErr := <-done:
		if !replay {
			want := "Target access settings changed before provisioning"
			if removeProfile {
				want = `unknown profile "codex"`
			}
			if refusal, ok := core.RefusalOf(startErr); !ok || !strings.Contains(refusal.Message(), want) {
				t.Errorf("retry admission: got %v, want refusal containing %q", startErr, want)
			}
			record, err := store.ReadFailedLaunchRecord(session.ID)
			if err != nil || !reflect.DeepEqual(record, failed) {
				t.Fatalf("retry changed failed launch: got %+v, %v, want %+v", record, err, failed)
			}
			return
		}
		if startErr != nil {
			t.Fatalf("replay admission: %v", startErr)
		}
	case <-ctx.Done():
		t.Fatal("recovery did not start")
	}
	want := "Destroy the session and create it again"
	if removeProfile {
		want = "harness profile disappeared before provisioning"
	}
	pollDaemonTest(t, daemonTestWait, "fresh configuration failure", func() bool {
		record, err := store.ReadDurableSessionRecord(session.ID)
		return err == nil && record != nil && record.State == core.SessionStateError && record.LastError != nil && strings.Contains(*record.LastError, want)
	})
}

func TestFreshWindowsCreateRejectsMalformedProjectBeforeHostContact(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	core.InstallScriptOnlyFake(bin, "ssh", "#!/bin/sh\n: > \"$MJ_TEST_INVALID_PROJECT_CONTACT\"\nexit 1\n")
	marker := filepath.Join(root, "contact")
	t.Setenv("MJ_TEST_INVALID_PROJECT_CONTACT", marker)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(root, "profile"))
	config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("invalid project")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := parityRuntimeState(t, loaded)
	if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(t.Context())) {
		t.Fatal("catalog already set")
	}
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	path := "relative/project"
	request := client.CreateSessionRequest{WorkspaceID: workspace.ID, ProfileID: "codex", BundleID: core.RawProjectContextID(path), ProjectDirectory: &path, TargetTemplateID: "winbox", Subagents: &policy, AdditionalMounts: []core.AdditionalMount{}, Title: "invalid"}
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	defer publisher.Drop()
	_, _, _, err = state.StartCreateSessionControlled(t.Context(), request, NewLifecycleControl(), publication, nil, false, core.ContainerSizeOverride{}, false)
	if err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("invalid project: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("target contacted: %v", err)
	}
}
