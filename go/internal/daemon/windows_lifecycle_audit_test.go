//go:build !windows

package daemon

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func TestWindowsLifecycleRelayProxy(t *testing.T) {
	path := os.Getenv("MJ_TEST_WINDOWS_LIFECYCLE_PROXY")
	if path == "" {
		return
	}
	stream, err := core.ConnectLocalStream(path)
	if err != nil {
		os.Exit(1)
	}
	go func() { _, _ = io.Copy(stream, os.Stdin); _ = stream.(interface{ CloseWrite() error }).CloseWrite() }()
	if _, err := io.Copy(os.Stdout, stream); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestWindowsLifecycleSuspendPreflight(t *testing.T) {
	if os.Getenv("MJ_TEST_WINDOWS_AUDIT_PREFLIGHT") == "" {
		return
	}
	spec, err := checkpoint.ReadJSONFrom[core.WorkerSuspendPreflightSpec](os.Stdin, "Windows lifecycle audit preflight")
	if err != nil {
		os.Exit(1)
	}
	for index := range spec.Repositories {
		spec.Repositories[index].Path = os.Getenv("MJ_TEST_WINDOWS_AUDIT_LOCAL_CHECKOUT")
	}
	result, err := checkpoint.SuspendPreflight(&spec, checkpoint.SystemGit{})
	if err != nil {
		os.Exit(1)
	}
	encoded, err := core.SerdeJSON(result)
	if err != nil {
		os.Exit(1)
	}
	fmt.Printf("%s\n", encoded)
	os.Exit(0)
}

func installWindowsLifecycleAuditSSH(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "commands")
	t.Setenv("MJ_TEST_WINDOWS_AUDIT_LOG", log)
	t.Setenv("MJ_TEST_WINDOWS_AUDIT_STATE", t.TempDir())
	core.InstallFakeCommand(bin, "scp", "echo scp >> \"$MJ_TEST_WINDOWS_AUDIT_LOG\"\nexit 98\n")
	core.InstallFakeCommand(bin, "gzip", "echo gzip >> \"$MJ_TEST_WINDOWS_AUDIT_LOG\"\nexit 98\n")
	script := `#!/bin/sh
probe_record() {
  name=$1 file=$2 status=44
  printf '__mj_probe_begin__ %s.stderr\n\n__mj_probe_end__\n__mj_probe_begin__ %s.stdout\n' "$name" "$name"
  if [ -f "$file" ]; then cat "$file"; status=0; fi
  printf '\n__mj_probe_end__\n__mj_probe_status__ %s %d\n' "$name" "$status"
}
for last; do :; done
printf '%s\n' "$*" >> "$MJ_TEST_WINDOWS_AUDIT_LOG"
case "$*" in *offline.test*) exit 99;; esac
case "$last" in
  *PROCESSOR_ARCHITECTURE*) printf 'MJOLNIR-SSH-SESSION-STARTED\n'; printf 'AMD64\n'; exit 0;;
  'echo MJOLNIR-SSH-SESSION-STARTED& '*hel.exe\"*|'echo MJOLNIR-SSH-SESSION-STARTED& '*tar.exe\"*|'echo MJOLNIR-SSH-SESSION-STARTED& '*where.exe\"*|'echo MJOLNIR-SSH-SESSION-STARTED& "git" '*|'echo MJOLNIR-SSH-SESSION-STARTED& "hostname"') ;;
  *) echo "unexpected generic Windows SSH command: $last" >&2; exit 98;;
esac
printf 'MJOLNIR-SSH-SESSION-STARTED\n'
case "$last" in
  *tar.exe*) cat >/dev/null; exit 0;;
  *read-suspend-records*)
    case "$last" in *suspend-operation.json*) probe_record suspend-operation.json "$MJ_TEST_WINDOWS_AUDIT_STATE/suspend-operation.json";; esac
    case "$last" in *suspend-request.json*) probe_record suspend-request.json "$MJ_TEST_WINDOWS_AUDIT_STATE/suspend-request.json";; esac
    case "$last" in *suspend-receipt.json*) probe_record suspend-receipt.json "$MJ_TEST_WINDOWS_AUDIT_STATE/suspend-receipt.json";; esac
    case "$last" in *suspend-restart.json*) probe_record suspend-restart.json "$MJ_TEST_WINDOWS_AUDIT_STATE/suspend-restart.json";; esac
    printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *write-suspend-record*suspend-operation.json*) cat > "$MJ_TEST_WINDOWS_AUDIT_STATE/suspend-operation.json"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *write-suspend-record*suspend-request.json*) cat > "$MJ_TEST_WINDOWS_AUDIT_STATE/suspend-request.json"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *write-suspend-record*suspend-receipt.json*) cat > "$MJ_TEST_WINDOWS_AUDIT_STATE/suspend-receipt.json"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *write-suspend-record*suspend-restart.json*) cat > "$MJ_TEST_WINDOWS_AUDIT_STATE/suspend-restart.json"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *write-private-file*restore.hel.zip*) cat > "$MJ_TEST_WINDOWS_AUDIT_STATE/restore.hel.zip"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *clear-suspend-records*) rm -f "$MJ_TEST_WINDOWS_AUDIT_STATE/suspend-operation.json" "$MJ_TEST_WINDOWS_AUDIT_STATE/suspend-request.json" "$MJ_TEST_WINDOWS_AUDIT_STATE/suspend-receipt.json" "$MJ_TEST_WINDOWS_AUDIT_STATE/suspend-restart.json"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *'"build-id"'*) printf '%s\n' "$MJ_TEST_WINDOWS_AUDIT_BUILD_ID"; exit 0;;
  *'identity-alive'*|*'liveness'*) printf 'alive\n'; exit 0;;
  *'--mode" "directory"'*) printf 'present\n'; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *'--mode" "ownership"'*) printf 'null\n'; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *'--mode" "settings"'*launch.json*) cat "$MJ_TEST_WINDOWS_AUDIT_STATE/launch.json"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *windows-git*"$MJ_TEST_WINDOWS_AUDIT_HEAD_REQUEST"*) printf '%s\n' "$MJ_TEST_WINDOWS_AUDIT_HEAD"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *windows-git*"$MJ_TEST_WINDOWS_AUDIT_BRANCH_REQUEST"*) printf '%s\n' "$MJ_TEST_WINDOWS_AUDIT_BRANCH"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *windows-git*"$MJ_TEST_WINDOWS_AUDIT_BRANCH_NAME_REQUEST"*) printf '%s\n' "$MJ_TEST_WINDOWS_AUDIT_BRANCH_NAME"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *windows-git*"$MJ_TEST_WINDOWS_AUDIT_REMOTE_REQUEST"*) printf 'origin\n'; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *windows-git*"$MJ_TEST_WINDOWS_AUDIT_ORIGIN_REQUEST"*) printf '%s\n' "$MJ_TEST_WINDOWS_AUDIT_ORIGIN"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *windows-git*"$MJ_TEST_WINDOWS_AUDIT_BRANCH_REMOTE_REQUEST"*) printf 'origin\n'; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *windows-git*"$MJ_TEST_WINDOWS_AUDIT_BRANCH_MERGE_REQUEST"*) printf 'refs/heads/master\n'; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *windows-git*"$MJ_TEST_WINDOWS_AUDIT_BRANCH_PUSH_REMOTE_REQUEST"*) printf 'origin\n'; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *windows-git*"$MJ_TEST_WINDOWS_AUDIT_PUSH_DEFAULT_REQUEST"*) printf 'origin\n'; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *windows-git*"$MJ_TEST_WINDOWS_AUDIT_ORIGIN_PUSH_REQUEST"*) printf '%s\n' "$MJ_TEST_WINDOWS_AUDIT_ORIGIN"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *windows-git*"$MJ_TEST_WINDOWS_AUDIT_HEAD_BARE_REQUEST"*) printf '%s\n' "$MJ_TEST_WINDOWS_AUDIT_HEAD"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *windows-git*"$MJ_TEST_WINDOWS_AUDIT_BRANCH_BARE_REQUEST"*) printf '%s\n' "$MJ_TEST_WINDOWS_AUDIT_BRANCH_NAME"; printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *'"hostname"'*) printf 'win.test\n'; exit 0;;
  *'"git" "--version"'*) printf 'git version 2.47.0.windows.1\n'; exit 0;;
  *--hel-run*) printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *where.exe*) printf 'home-entered\r\n'; exit 1;;
  *'"read-launch"'*)
    if [ -f "$MJ_TEST_WINDOWS_AUDIT_STATE/published" ]; then
      launch_state=pending
      if [ -f "$MJ_TEST_WINDOWS_AUDIT_STATE/accepted" ]; then launch_state=accepted; fi
      printf '{"revision":2,"operation_id":"%s","state":"%s","build_id":"%s","boot_inputs":"boot.json"}\n' "$(cat "$MJ_TEST_WINDOWS_AUDIT_STATE/published")" "$launch_state" "$MJ_TEST_WINDOWS_AUDIT_BUILD_ID"
    else
      printf '{"revision":1,"state":"cutover"}\n'
    fi
    exit 0;;
  *'"reset-root"'*) rm -f "$MJ_TEST_WINDOWS_AUDIT_STATE/published"; printf 'revoked\n'; exit 0;;
  *'"publish-launch"'*)
    printf '%s\n' "$last" | sed -n 's/.*"--operation-id" "\([^"]*\)".*/\1/p' > "$MJ_TEST_WINDOWS_AUDIT_STATE/published"
    rm -f "$MJ_TEST_WINDOWS_AUDIT_STATE/accepted"
    printf 'published\n'; exit 0;;
  *'hel.exe" "--version"'*) printf '%s\n' "$MJ_TEST_WINDOWS_AUDIT_BUILD_ID"; exit 0;;
  *'"finish-cutover"'*) printf 'published\n'; exit 0;;
  *'"worker" "launch"'*) : > "$MJ_TEST_WINDOWS_AUDIT_STATE/accepted"; exit 0;;
  *'"worker" "stop"'*) if [ -f "$MJ_TEST_WINDOWS_AUDIT_STATE/launch.pid" ]; then kill "$(cat "$MJ_TEST_WINDOWS_AUDIT_STATE/launch.pid")" 2>/dev/null || true; fi; exit 0;;
  *'"suspend-preflight"'*) MJ_TEST_WINDOWS_AUDIT_PREFLIGHT=1 "$MJ_TEST_WINDOWS_AUDIT_PROXY_EXE" -test.run '^TestWindowsLifecycleSuspendPreflight$' -test.v | grep --line-buffered '^{'; exit 0;;
  *'--mode" "probe"'*)
    startup=null
    if [ -f "$MJ_TEST_WINDOWS_AUDIT_STATE/worker-startup.json" ]; then startup=$(cat "$MJ_TEST_WINDOWS_AUDIT_STATE/worker-startup.json"); fi
    printf '{"startup":%s,"exit":null,"pids":[],"holder":"free"}\n' "$startup"
    printf 'hel-run-start\n\nhel-run-exit: 0\n' >&2; exit 0;;
  *'"worker" "proxy"'*)
    if [ -n "$MJ_TEST_WINDOWS_AUDIT_STAND_IN" ]; then
      MJ_TEST_LATCH_RELAY_ROOT="$MJ_TEST_WINDOWS_AUDIT_STATE" MJ_TEST_LATCH_RELAY_STARTS="$MJ_TEST_WINDOWS_AUDIT_STATE/relay-starts" "$MJ_TEST_WINDOWS_AUDIT_PROXY_EXE" -test.run '^TestLatchRelayChildServesStdio$' -test.v 2>> "$MJ_TEST_WINDOWS_AUDIT_STATE/proxy-errors" | tee -a "$MJ_TEST_WINDOWS_AUDIT_STATE/proxy-output" | grep --line-buffered '^{'
    else
      "$MJ_TEST_WINDOWS_AUDIT_PROXY_EXE" -test.run '^TestWindowsLifecycleRelayProxy$' -test.v | grep --line-buffered '^{'
    fi
    exit 0;;
  *'"prepare-harness"'*) exit 0;;
  *hel.exe*) cat >/dev/null; exit 0;;
  *"git"*) exit 0;;
  *) echo "unimplemented direct Windows lifecycle command: $last" >&2; exit 99;;
esac
`
	installWindowsOrderingSSH(t, bin, script)
	return log
}

func verifyWindowsLifecycleAudit(t *testing.T, workerRoot, sessionID, log string, rejectUnchecked bool) {
	t.Helper()
	resumed := resumeDurableRecord(t, sessionID)
	if resumed.State != core.SessionStateRunning {
		t.Fatalf("state after resume = %v", resumed.State)
	}
	materialized, err := store.LoadMaterializedSession(sessionID)
	liveMust(t, err)
	transcript, err := core.SerdeJSON(materialized.Transcript)
	liveMust(t, err)
	if !strings.Contains(string(transcript), "while this session was stopped") {
		t.Fatalf("resume divergence notice is missing: %s", transcript)
	}
	archive, err := checkpoint.ReadCheckpointManifest(filepath.Join(workerRoot, "restore.hel.zip"))
	liveMust(t, err)
	if len(archive.Repositories) != 1 || archive.Repositories[0].Metadata.RelativeDestination != "checkout" {
		t.Fatalf("restore archive repositories = %+v", archive.Repositories)
	}
	commands, err := os.ReadFile(log)
	liveMust(t, err)
	for _, step := range []string{"tar.exe", "build-id", "suspend-preflight", "suspend-operation.json", "windows-cleanup", "write-private-file", "restore-checkpoint", "windows-git", `"worker" "launch"`} {
		if !strings.Contains(string(commands), step) {
			t.Errorf("lifecycle did not exercise %s:\n%s", step, commands)
		}
	}
	if rejectUnchecked && strings.Contains(string(commands), "other.example") {
		t.Fatalf("provisioning used unchecked connection settings:\n%s", commands)
	}
}

func TestWindowsSuspendRestartResumeLifecycleAudit(t *testing.T) {
	windowsLifecycleAudit(t, false, false, false, false)
}

func TestWindowsResumeProvisioningUsesCheckedConnectionSettings(t *testing.T) {
	windowsLifecycleAudit(t, true, false, false, false)
}

func TestWindowsResumeRefusalKeepsWorkspaceAndDraft(t *testing.T) {
	windowsLifecycleAudit(t, true, false, true, false)
}

func TestWindowsResumeQueuedBehindSuspend(t *testing.T) {
	windowsLifecycleAudit(t, false, true, false, false)
}

func TestWindowsResumeIntoAnotherWorkspace(t *testing.T) {
	windowsLifecycleAudit(t, false, false, true, false)
}

func TestWindowsConnectedParentResumeResumesStoppedChild(t *testing.T) {
	windowsLifecycleAudit(t, false, false, false, true)
}

func windowsLifecycleAudit(t *testing.T, changeDuringProvisioning, queueBehindSuspend, otherWorkspace, connectedParent bool) {
	const child = "MJ_TEST_WINDOWS_LIFECYCLE_AUDIT"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_TEST_WINDOWS_AUDIT_CHANGE_SETTINGS", strconv.FormatBool(changeDuringProvisioning)).
			Env("MJ_TEST_WINDOWS_AUDIT_QUEUE_SUSPEND", strconv.FormatBool(queueBehindSuspend)).
			Env("MJ_TEST_WINDOWS_AUDIT_OTHER_WORKSPACE", strconv.FormatBool(otherWorkspace)).
			Env("MJ_TEST_WINDOWS_AUDIT_CONNECTED_PARENT", strconv.FormatBool(connectedParent)).
			Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10)).
			IsolatedStore(t.TempDir()))
		return
	}
	changeDuringProvisioning = os.Getenv("MJ_TEST_WINDOWS_AUDIT_CHANGE_SETTINGS") == "1"
	queueBehindSuspend = os.Getenv("MJ_TEST_WINDOWS_AUDIT_QUEUE_SUSPEND") == "1"
	otherWorkspace = os.Getenv("MJ_TEST_WINDOWS_AUDIT_OTHER_WORKSPACE") == "1"
	connectedParent = os.Getenv("MJ_TEST_WINDOWS_AUDIT_CONNECTED_PARENT") == "1"
	installIsolatedWriter(t)
	log := installWindowsLifecycleAuditSSH(t)
	defer func() {
		if t.Failed() {
			commands, _ := os.ReadFile(log)
			t.Logf("Windows SSH commands:\n%s", commands)
			for _, name := range []string{"relay-starts", "proxy-output", "proxy-errors"} {
				data, _ := os.ReadFile(filepath.Join(os.Getenv("MJ_TEST_WINDOWS_AUDIT_STATE"), name))
				t.Logf("%s:\n%s", name, data)
			}
		}
	}()
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	t.Setenv("MJ_TEST_WINDOWS_AUDIT_BUILD_ID", core.WorkerBuildID())

	directory := liveTestDirectory(t)
	workerRoot := filepath.Join(directory, core.LatchRelaySession)
	relayRoot := workerRoot
	t.Setenv("MJ_TEST_WINDOWS_AUDIT_STATE", workerRoot)
	localCheckout := filepath.Join(directory, "checkout")
	t.Setenv("MJ_TEST_WINDOWS_AUDIT_LOCAL_CHECKOUT", localCheckout)
	store.TestGit(directory, []string{"clone", controller.CommittedRepository(t), localCheckout})
	localOrigin := store.TestGit(localCheckout, []string{"remote", "get-url", "origin"})
	store.TestGit(localCheckout, []string{"remote", "set-url", "origin", "https://example.test/checkout.git"})
	checkout := `C:\Users\dev\checkout`
	// The environment of a local read of a checkout: the unattended one,
	// with Git's messages in English.
	var unattended core.CommandSpec
	core.UnattendedGitEnvironment(&unattended)
	unattended.Env["LC_ALL"] = "C"
	gitRequest := func(name string, args ...string) {
		encoded, err := core.EncodeWindowsGitRequest(core.WindowsGitRequest{Args: append([]string{"-C", checkout}, args...), Env: unattended.Env})
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, encoded)
	}
	gitRequest("MJ_TEST_WINDOWS_AUDIT_HEAD_REQUEST", "rev-parse", "HEAD")
	gitRequest("MJ_TEST_WINDOWS_AUDIT_BRANCH_REQUEST", "symbolic-ref", "HEAD")
	gitRequest("MJ_TEST_WINDOWS_AUDIT_BRANCH_NAME_REQUEST", "branch", "--show-current")
	gitRequest("MJ_TEST_WINDOWS_AUDIT_REMOTE_REQUEST", "remote")
	gitRequest("MJ_TEST_WINDOWS_AUDIT_ORIGIN_REQUEST", "remote", "get-url", "origin")
	gitRequest("MJ_TEST_WINDOWS_AUDIT_BRANCH_REMOTE_REQUEST", "config", "--get", "branch.master.remote")
	gitRequest("MJ_TEST_WINDOWS_AUDIT_BRANCH_MERGE_REQUEST", "config", "--get", "branch.master.merge")
	gitRequest("MJ_TEST_WINDOWS_AUDIT_BRANCH_PUSH_REMOTE_REQUEST", "config", "--get", "branch.master.pushRemote")
	gitRequest("MJ_TEST_WINDOWS_AUDIT_PUSH_DEFAULT_REQUEST", "config", "--get", "remote.pushDefault")
	gitRequest("MJ_TEST_WINDOWS_AUDIT_ORIGIN_PUSH_REQUEST", "remote", "get-url", "--push", "--all", "origin")
	gitRequestBare := func(name string, args ...string) {
		encoded, err := core.EncodeWindowsGitRequest(core.WindowsGitRequest{Args: append([]string{"-C", checkout}, args...)})
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, encoded)
	}
	gitRequestBare("MJ_TEST_WINDOWS_AUDIT_HEAD_BARE_REQUEST", "rev-parse", "--verify", "--quiet", "HEAD")
	gitRequestBare("MJ_TEST_WINDOWS_AUDIT_BRANCH_BARE_REQUEST", "symbolic-ref", "--quiet", "--short", "HEAD")
	for _, path := range []string{workerRoot, relayRoot} {
		liveMust(t, os.MkdirAll(path, 0o777))
	}
	seedLiveSession(t, workerRoot, relayRoot)
	win := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: `.local\share\hel\workspaces`}
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["winbox"] = win
		return struct{}{}, nil
	})
	liveMust(t, err)
	workspace, err := store.CreateWorkspace("Windows lifecycle audit")
	liveMust(t, err)
	session := store.CheckpointTestSession(core.LatchRelaySession)
	session.WorkspaceID = workspace.ID
	session.TargetTemplateID = "winbox"
	settings := core.TargetRuntimeSettingsFromTemplate(win)
	session.TargetRuntime = &settings
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + session.ID}
	session.NoProjectMemory = true
	session.Project = &core.ProjectBundleSnapshot{
		Bundle:     store.LocalBundle(checkout),
		Identities: map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityLocal{Root: checkout}},
		NetworkSources: map[string]core.NetworkGitSource{
			"project": {FetchURL: "https://example.test/checkout.git", PushURLs: []string{"https://example.test/checkout.git"}},
		},
		PlainDirectories: []string{},
	}
	session.ProjectDirectory = &checkout
	const parentID = "33333333333333333333333333333333"
	if connectedParent {
		parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
		parent.TargetTemplateID = "offline"
		parent.Target = core.TargetLocatorSshBare{Host: "offline.test", Workspace: `.local\share\hel\workspaces\` + parentID}
		parentSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "offline.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
		parent.TargetRuntime = &parentSettings
		_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
			config.Targets["offline"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "offline.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`}
			return struct{}{}, nil
		})
		liveMust(t, err)
		resumeSaveSession(t, &parent)
		resumeRegisterSubagent(t, &session, runtimeTestSubagent(session.ID, parentID), true)
	} else {
		liveMust(t, store.SaveSession(&session))
	}
	loaded, err := controller.ControllerLoad()
	liveMust(t, err)
	backend, err := targets.BackendLocator(session.Target, &session, &loaded.Config)
	liveMust(t, err)
	launch, err := workerlaunch.CurrentWorkerLaunchConfig(&loaded.Config, &loaded.State, session.ID, &backend)
	liveMust(t, err)
	launch.Cwd = localCheckout
	launch.HarnessHome = filepath.Join(workerRoot, "profile")
	launch.BridgeCommand = "/usr/bin/false"
	launch.RunMode = core.WorkerRunModeCheckpointOnly
	encodedLaunch, err := core.SerdeJSON(launch)
	liveMust(t, err)
	liveMust(t, os.WriteFile(filepath.Join(workerRoot, "launch.json"), encodedLaunch, 0o666))
	empty := core.MaterializedSessionEmpty(session.ID)
	liveMust(t, store.SaveMaterializedSession(&empty))
	nativeDir := filepath.Join(workerRoot, "profile", "sessions", "2026", "08", "14")
	liveMust(t, os.MkdirAll(nativeDir, 0o777))
	liveMust(t, os.WriteFile(filepath.Join(nativeDir, "rollout-native-session.jsonl"), []byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"native-session\"}}\n"), 0o666))

	workerContext, stopWorker := context.WithCancel(context.Background())
	workerDone := make(chan error, 1)
	workerRunning := true
	go func() { workerDone <- worker.RunDaemon(workerContext, workerRoot, launch) }()
	defer func() {
		stopWorker()
		if workerRunning {
			select {
			case err := <-workerDone:
				if err != nil {
					t.Errorf("real worker: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("real worker did not stop")
			}
		}
	}()
	for accepting := time.Now().Add(10 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(workerRoot, "control.sock")); err == nil {
			break
		}
		select {
		case err := <-workerDone:
			workerRunning = false
			t.Fatalf("real worker exited before accepting: %v", err)
		default:
		}
		if time.Now().After(accepting) {
			t.Fatal("real worker never accepted")
		}
		time.Sleep(10 * time.Millisecond)
	}
	executable, err := os.Executable()
	liveMust(t, err)
	t.Setenv("MJ_TEST_WINDOWS_AUDIT_PROXY_EXE", executable)
	t.Setenv("MJ_TEST_WINDOWS_LIFECYCLE_PROXY", filepath.Join(workerRoot, "control.sock"))
	spec := core.NewCommandSpec(executable, []string{"-test.run=^TestWindowsLifecycleRelayProxy$"})
	spec.Env["MJ_TEST_WINDOWS_LIFECYCLE_PROXY"] = filepath.Join(workerRoot, "control.sock")
	channels, err := sessionruntime.SpawnSessionManager(t.Context())
	liveMust(t, err)
	t.Cleanup(channels.Shutdown.Close)
	liveMust(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{{SessionID: session.ID, Spec: spec}}))
	_, err = channels.Control.WaitForSession(t.Context(), session.ID, 10*time.Second)
	liveMust(t, err)
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, channels.Control.SessionGate)
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, channels.Control.SessionGate, upgrades.Observer(), nil, controller.ControllerLoad)
	syncRuntime := weak.Make(state)
	channels.Control.InstallSyncRepositoryProvider(func(id string, repositories *[]core.SyncRepository) (sessionruntime.SyncInputs, error) {
		runtime := syncRuntime.Value()
		if runtime == nil {
			return sessionruntime.SyncInputs{}, fmt.Errorf("daemon stopped before repository resolution")
		}
		synced := withOwner(runtime, func(owner *runtimeStateOwner) controller.Controller {
			source := owner.controller()
			return controller.Controller{Config: core.DeepClone(source.Config), State: source.State}
		})
		inputs, err := synced.LiveSyncInputs(id, core.ProcessExecutor{}, repositories)
		if err != nil {
			return sessionruntime.SyncInputs{}, err
		}
		for index := range inputs.Repositories {
			inputs.Repositories[index].Checkout = localCheckout
			inputs.Repositories[index].OriginOverride = &localOrigin
		}
		return inputs, nil
	})
	if queueBehindSuspend {
		reached, proceed, remove := hookPair(&suspendAfterAcceptanceTestHook)
		defer remove()
		suspendDone := make(chan error, 1)
		go func() { suspendDone <- state.SuspendSession(t.Context(), session.ID) }()
		waitHook(t, reached, "accepted Windows suspend")
		resumeDone := make(chan error, 1)
		go func() {
			resumeDone <- state.ResumeSession(t.Context(), client.ResumeSessionRequest{
				SessionID:        session.ID,
				WorkspaceID:      workspace.ID,
				ProfileID:        session.LastProfile,
				TargetTemplateID: session.TargetTemplateID,
			})
		}()
		pollDaemonTest(t, daemonTestWait, "resume queued behind suspend", func() bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool {
				_, queued := owner.lifecycleIntents[session.ID]
				return queued
			})
		})
		proceed <- struct{}{}
		liveMust(t, <-suspendDone)
		liveMust(t, <-resumeDone)
		stopWorker()
		select {
		case err := <-workerDone:
			workerRunning = false
			if err != nil {
				t.Fatalf("real worker stopped: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("real worker did not stop after suspend")
		}
		verifyWindowsLifecycleAudit(t, workerRoot, session.ID, log, false)
		return
	}
	suspendContext, cancelSuspend := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancelSuspend()
	liveMust(t, state.SuspendSession(suspendContext, session.ID))
	stopped := resumeDurableRecord(t, session.ID)
	if stopped.State != core.SessionStateStopped {
		t.Fatalf("state after suspend = %v", stopped.State)
	}
	stopWorker()
	select {
	case err := <-workerDone:
		workerRunning = false
		if err != nil {
			t.Fatalf("real worker stopped: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("real worker did not stop after suspend")
	}

	store.TestGit(localCheckout, []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "edited while stopped"})
	t.Setenv("MJ_TEST_WINDOWS_AUDIT_HEAD", store.TestGit(localCheckout, []string{"rev-parse", "HEAD"}))
	t.Setenv("MJ_TEST_WINDOWS_AUDIT_BRANCH", store.TestGit(localCheckout, []string{"symbolic-ref", "HEAD"}))
	t.Setenv("MJ_TEST_WINDOWS_AUDIT_BRANCH_NAME", store.TestGit(localCheckout, []string{"branch", "--show-current"}))
	t.Setenv("MJ_TEST_WINDOWS_AUDIT_ORIGIN", "https://example.test/checkout.git")
	liveMust(t, channels.Shutdown.Shutdown(t.Context()))
	t.Setenv("MJ_TEST_WINDOWS_AUDIT_STAND_IN", "1")
	state = testRuntimeStateLoadingTheStore(t)
	if connectedParent {
		liveMust(t, store.SetSubagentResumeWithParent(session.ID, true))
		var manager *testRemoteManager
		state, manager = resumeStoreRuntimeWithManager(t, parentID)
		liveMust(t, manager.publisher.Publish(t.Context(), parentID, client.ManagedSessionView{Connected: true}))
		resumeWaitConnected(t, manager, parentID)
	}
	resumeContext, cancelResume := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancelResume()
	request := client.ResumeSessionRequest{
		SessionID:        session.ID,
		WorkspaceID:      workspace.ID,
		ProfileID:        session.LastProfile,
		TargetTemplateID: session.TargetTemplateID,
	}
	if otherWorkspace {
		destination, err := store.CreateWorkspace("Resume destination")
		liveMust(t, err)
		request.WorkspaceID = destination.ID
	}
	if otherWorkspace {
		liveMust(t, store.SaveTerminalDraft(session.ID, "audit", 42, 1, core.DetachedSessionDraft{Text: "unfinished draft"}))
	}
	if !changeDuringProvisioning {
		if connectedParent {
			parentRequest := client.ResumeSessionRequest{SessionID: parentID, WorkspaceID: workspace.ID, ProfileID: session.LastProfile, TargetTemplateID: "offline"}
			liveMust(t, state.ResumeSession(resumeContext, parentRequest))
			commands, err := os.ReadFile(log)
			liveMust(t, err)
			if strings.Contains(string(commands), "offline.test") {
				t.Fatal("connected parent contacted its unavailable SSH host")
			}
		} else {
			liveMust(t, state.ResumeSession(resumeContext, request))
		}
	} else {
		reached, proceed, remove := hookPair(&resumeProvisioningTestHook)
		defer remove()
		done := make(chan error, 1)
		go func() { done <- state.ResumeSession(resumeContext, request) }()
		waitHook(t, reached, "resume provisioning")
		_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
			changed := win
			changed.SSH.ExtraArgs = []string{"-o", "HostName=other.example"}
			config.Targets["winbox"] = changed
			return struct{}{}, nil
		})
		liveMust(t, err)
		proceed <- struct{}{}
		if err := <-done; err == nil || !strings.Contains(err.Error(), "connection settings changed") {
			t.Fatalf("changed connection settings were not refused: %v", err)
		}
		if current := resumeDurableRecord(t, session.ID); current.State != core.SessionStateStopped {
			t.Fatalf("state after refused resume = %v", current.State)
		}
		if otherWorkspace {
			current := resumeDurableRecord(t, session.ID)
			if current.WorkspaceID != workspace.ID {
				t.Fatalf("refused resume moved session to workspace %q", current.WorkspaceID)
			}
			original, err := store.ListDetachedDrafts(workspace.ID)
			liveMust(t, err)
			destination, err := store.ListDetachedDrafts(request.WorkspaceID)
			liveMust(t, err)
			if len(original) != 1 || original[0].Text != "unfinished draft" || len(destination) != 0 {
				t.Fatalf("drafts after refusal: original=%+v destination=%+v", original, destination)
			}
		}
		commands, err := os.ReadFile(log)
		liveMust(t, err)
		if strings.Contains(string(commands), "other.example") {
			t.Fatal("provisioning used unchecked connection settings")
		}
		return
	}
	resumed := resumeDurableRecord(t, session.ID)
	if resumed.WorkspaceID != request.WorkspaceID {
		t.Fatalf("workspace after resume = %q, want %q", resumed.WorkspaceID, request.WorkspaceID)
	}
	if resumed.State != core.SessionStateRunning {
		t.Fatalf("state after resume = %v", resumed.State)
	}
	if otherWorkspace {
		original, err := store.ListDetachedDrafts(workspace.ID)
		liveMust(t, err)
		destination, err := store.ListDetachedDrafts(request.WorkspaceID)
		liveMust(t, err)
		if len(original) != 0 || len(destination) != 1 || destination[0].Text != "unfinished draft" {
			t.Fatalf("drafts after resume: original=%+v destination=%+v", original, destination)
		}
	}
	materialized, err := store.LoadMaterializedSession(session.ID)
	liveMust(t, err)
	transcript, err := core.SerdeJSON(materialized.Transcript)
	liveMust(t, err)
	if !strings.Contains(string(transcript), "while this session was stopped") {
		t.Fatalf("resume divergence notice is missing: %s", transcript)
	}
	archive, err := checkpoint.ReadCheckpointManifest(filepath.Join(workerRoot, "restore.hel.zip"))
	liveMust(t, err)
	if len(archive.Repositories) != 1 || archive.Repositories[0].Metadata.RelativeDestination != "checkout" {
		t.Fatalf("restore archive repositories = %+v", archive.Repositories)
	}
	commands, err := os.ReadFile(log)
	liveMust(t, err)
	for _, step := range []string{"tar.exe", "build-id", "suspend-preflight", "suspend-operation.json", "windows-cleanup", "write-private-file", "restore-checkpoint", "windows-git", `"worker" "launch"`} {
		if !strings.Contains(string(commands), step) {
			t.Errorf("lifecycle did not exercise %s:\n%s", step, commands)
		}
	}
	if changeDuringProvisioning && strings.Contains(string(commands), "other.example") {
		t.Fatalf("provisioning used unchecked connection settings:\n%s", commands)
	}
}

func TestParentSuspendCascadesToNewPOSIXChild(t *testing.T) {
	if !resumeInIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*resumeTestTimeout)
	defer cancel()
	workspace, err := store.CreateWorkspace("New child during suspend")
	resumeMust(t, err)
	parent := runtimeTestSession("11111111111111111111111111111111", workspace.ID, core.SessionStateProvisioning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession("22222222222222222222222222222222", workspace.ID, core.SessionStateStopped)
	resumeRegisterSubagent(t, &child, runtimeTestSubagent(child.ID, parent.ID), true)
	state, _ := resumeStoreRuntimeWithManager(t, parent.ID)
	reached, proceed, remove := hookPair(&suspendAfterAcceptanceTestHook)
	defer remove()
	done := make(chan error, 1)
	go func() { done <- state.SuspendSession(ctx, parent.ID) }()
	waitHook(t, reached, "parent suspend accepted")
	child.State = core.SessionStateProvisioning
	resumeSaveLifecycleSession(t, &child)
	remove()
	proceed <- struct{}{}
	resumeMust(t, <-done)
	if got, found := resumeDurableState(t, child.ID); !found || got != core.SessionStateStopped {
		t.Fatalf("child state = %v (found %v), want Stopped", got, found)
	}
	if got, found := resumeDurableState(t, parent.ID); !found || got != core.SessionStateStopped {
		t.Fatalf("parent state = %v (found %v), want Stopped", got, found)
	}
}

func TestWindowsRepeatedSuspendDoesNotContactHost(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	log := installWindowsLifecycleAuditSSH(t)
	workspace, err := store.CreateWorkspace("Stopped Windows checkout")
	liveMust(t, err)
	session := runtimeTestSession("44444444444444444444444444444444", workspace.ID, core.SessionStateStopped)
	project := `C:\work\checkout`
	session.ProjectDirectory = &project
	session.TargetTemplateID = "winbox"
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "offline.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`, Permissions: core.PermissionModeGuardian})
	session.TargetRuntime = &settings
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["winbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "offline.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`, Permissions: core.PermissionModeGuardian}
		return struct{}{}, nil
	})
	liveMust(t, err)
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)
	liveMust(t, state.SuspendSession(t.Context(), session.ID))
	if got := resumeDurableRecord(t, session.ID); got.State != core.SessionStateStopped {
		t.Fatalf("state after repeated suspend = %v", got.State)
	}
	if commands, err := os.ReadFile(log); err == nil && len(commands) != 0 {
		t.Fatalf("repeated suspend contacted host: %s", commands)
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
