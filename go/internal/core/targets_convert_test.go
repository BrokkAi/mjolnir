// Port of the tests in mj-core/src/targets/convert.rs.

package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// hasArgumentPair reports whether args holds first immediately followed by
// second (Rust: args.windows(2).any(|pair| pair == [first, second])).
func hasArgumentPair(args []string, first, second string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == first && args[i+1] == second {
			return true
		}
	}
	return false
}

func conversionErrorKind(err error) (TargetConversionErrorKind, bool) {
	var conversion *TargetConversionError
	if !errors.As(err, &conversion) {
		return 0, false
	}
	return conversion.Kind, true
}

func TestEverySshLocatorChecksHostAndPreservesTheSavedConnection(t *testing.T) {
	user := "builder"
	identity := "/keys/my key"
	connection := SshConnection{
		Host:         "original.test",
		User:         &user,
		IdentityFile: &identity,
		ExtraArgs:    []string{"-p", "2222"},
	}
	owner := "owner"
	locators := []TargetLocator{
		TargetLocatorSshHostBare{Host: connection.Host, DataRoot: "/old"},
		TargetLocatorSshBare{Host: connection.Host, Workspace: "workspace"},
		TargetLocatorSshPodman{Host: connection.Host, ContainerID: "podman-id", WorkspaceStorage: PodmanWorkspaceLocatorContainerLayer{}, BorrowedFrom: &owner},
		TargetLocatorSshDocker{Host: connection.Host, ContainerID: "docker-id"},
		TargetLocatorSshAppleContainer{Host: connection.Host, ContainerID: "apple-id"},
		TargetLocatorSshNitro{Host: connection.Host, ContainerID: "nitro-id"},
	}
	for _, locator := range locators {
		runtime := TargetRuntimeSettingsFromTemplate(TargetTemplateLocalBare{})
		runtime.Kind = LocatorKindName(locator)
		runtime.Connection = TargetConnectionSsh{SSH: connection}
		backend, err := TargetsTargetLocatorFromRecordedTarget(RecordedTarget{Locator: locator, Runtime: &runtime, SessionID: "session"})
		if err != nil {
			t.Fatal(err)
		}
		if backend.SSH == nil {
			t.Fatalf("%s has no ssh target", backend.Kind)
		}
		ssh := backend.SSH
		if ssh.Destination != "builder@original.test" {
			t.Fatal(ssh.Destination)
		}
		if !hasArgumentPair(ssh.SSHArgs, "-i", "/keys/my key") || !hasArgumentPair(ssh.SSHArgs, "-p", "2222") {
			t.Fatalf("%v", ssh.SSHArgs)
		}
		replaced := connection
		replaced.Host = "replacement.test"
		runtime.Connection = TargetConnectionSsh{SSH: replaced}
		_, err = TargetsTargetLocatorFromRecordedTarget(RecordedTarget{Locator: locator, Runtime: &runtime, SessionID: "session"})
		if kind, ok := conversionErrorKind(err); !ok || kind != TargetConversionErrorSshHostMismatch {
			t.Fatalf("%v", err)
		}
		runtime.Kind = "local-bare"
		_, err = TargetsTargetLocatorFromRecordedTarget(RecordedTarget{Locator: locator, Runtime: &runtime, SessionID: "session"})
		if kind, ok := conversionErrorKind(err); !ok || kind != TargetConversionErrorRecordedKindMismatch {
			t.Fatalf("%v", err)
		}
	}
}

// `os = "windows"` reaches an execution plan for a bare runtime only. An EC2
// locator has no SSH connection of its own to carry it (its access comes from
// the AWS settings), so the rest are every SSH locator.
func TestAWindowsHostConvertsForABareRuntimeOnlyAndSurvivesTheStoredRuntime(t *testing.T) {
	connection := SshConnection{Host: "win.test", Os: SshHostOsWindows}
	locators := []TargetLocator{
		TargetLocatorSshHostBare{Host: connection.Host, DataRoot: "/old"},
		TargetLocatorSshBare{Host: connection.Host, Workspace: "workspace"},
		TargetLocatorSshPodman{Host: connection.Host, ContainerID: "podman-id", WorkspaceStorage: PodmanWorkspaceLocatorContainerLayer{}},
		TargetLocatorSshDocker{Host: connection.Host, ContainerID: "docker-id"},
		TargetLocatorSshAppleContainer{Host: connection.Host, ContainerID: "apple-id"},
		TargetLocatorSshNitro{Host: connection.Host, ContainerID: "nitro-id"},
	}
	for _, locator := range locators {
		runtime := TargetRuntimeSettingsFromTemplate(TargetTemplateLocalBare{})
		runtime.Kind = LocatorKindName(locator)
		runtime.Connection = TargetConnectionSsh{SSH: connection}
		// The stored form carries the host's system, and a POSIX one omits it.
		stored, err := json.Marshal(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(stored), `"os":"windows"`) {
			t.Fatalf("%s", stored)
		}
		var restored TargetRuntimeSettings
		if err := json.Unmarshal(stored, &restored); err != nil {
			t.Fatal(err)
		}
		converted, err := TargetsTargetLocatorFromRecordedTarget(RecordedTarget{Locator: locator, Runtime: &restored, SessionID: "session"})
		if _, bare := locator.(TargetLocatorSshBare); bare {
			if err != nil {
				t.Fatal(err)
			}
			if converted.Kind != TargetsTargetLocatorSshBare || converted.SSH.Os != SshHostOsWindows {
				t.Fatalf("%+v", converted)
			}
			continue
		}
		var conversion *TargetConversionError
		if !errors.As(err, &conversion) || conversion.Kind != TargetConversionErrorWindowsHostNeedsBareRuntime ||
			conversion.Locator != LocatorKindName(locator) {
			t.Fatalf("%s: %v", LocatorKindName(locator), err)
		}
	}
	posix := connection
	posix.Os = SshHostOsPosix
	encoded, err := json.Marshal(posix)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"os"`) {
		t.Fatalf("%s", encoded)
	}
}

// Hard-won: #1018: removing a target template left running sessions without the access data needed to reconnect.
func TestRecordedEc2AccessPreservesRegionProfileAndIdentityWithoutLaunchTemplate(t *testing.T) {
	template, err := UnmarshalTargetTemplateJSON([]byte(`{
		"kind":"aws-ec2", "aws_profile":"production", "region":"eu-west-1",
		"launch_template":"creation-only", "ssh_user":"ubuntu", "identity_file":"/keys/ec2",
		"ssh_args":["-p","2222"]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	runtime := TargetRuntimeSettingsFromTemplate(template)
	encoded, err := json.Marshal(runtime)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "creation-only") {
		t.Fatal(string(encoded))
	}
	var decoded TargetRuntimeSettings
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	address := "10.0.0.1"
	locator := TargetLocatorAwsEc2{InstanceID: "i-original", Address: &address}
	backend, err := TargetsTargetLocatorFromRecordedTarget(RecordedTarget{Locator: locator, Runtime: &decoded, SessionID: "session"})
	if err != nil {
		t.Fatal(err)
	}
	if backend.Kind != TargetsTargetLocatorAwsEc2 {
		t.Fatal(backend.Kind)
	}
	if backend.Profile != "production" || backend.Region != "eu-west-1" || backend.InstanceID != "i-original" {
		t.Fatalf("%+v", backend)
	}
	if backend.SSH.Destination != "ubuntu@10.0.0.1" {
		t.Fatal(backend.SSH.Destination)
	}
	if !hasArgumentPair(backend.SSH.SSHArgs, "-i", "/keys/ec2") || !hasArgumentPair(backend.SSH.SSHArgs, "-p", "2222") {
		t.Fatalf("%v", backend.SSH.SSHArgs)
	}
}

// effectiveSSHOption is the value OpenSSH would use for key: the first
// `-o key=value` (or `-okey=value`) on the command line wins, as `ssh -G`
// shows.
func effectiveSSHOption(args []string, key string) (string, bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		var option string
		if arg == "-o" {
			if i+1 >= len(args) {
				continue
			}
			i++
			option = args[i]
		} else if rest, ok := strings.CutPrefix(arg, "-o"); ok {
			option = rest
		} else {
			continue
		}
		name, value := option, ""
		if index := strings.IndexAny(option, "= "); index >= 0 {
			name, value = option[:index], option[index+1:]
		}
		if strings.EqualFold(strings.TrimSpace(name), key) {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

// Hard-won: aa4e0b51: OpenSSH used Mjolnir accept-new before the user's strict host-key requirement.
func TestUserExtraArgsCanRequireStrictHostKeyChecking(t *testing.T) {
	args := SSHArgsWithIdentity([]string{"-o", "StrictHostKeyChecking=yes"}, nil)
	if value, ok := effectiveSSHOption(args, "StrictHostKeyChecking"); !ok || value != "yes" {
		t.Fatalf("%q", value)
	}
	args = SSHArgsWithIdentity([]string{"-oUserKnownHostsFile=/k"}, nil)
	if value, ok := effectiveSSHOption(args, "UserKnownHostsFile"); !ok || value != "/k" {
		t.Fatalf("%q", value)
	}
}

// A Windows controller read `\srv/<id>`, which WorkspaceFor gives for the
// prefix `./\srv`, as the absolute path `/srv/<id>` (#2310). Only the Windows
// lane can see that; the rule holds on every controller.
func TestAPosixHostsWorkspaceKeepsItsBackslashes(t *testing.T) {
	const sessionID = "0123456789abcdef0123456789abcdef"
	template := TargetTemplateSshBare{SSH: SshConnection{Host: "box.test"}, WorkspacePrefix: `./\srv`}
	ssh := SshTargetFromSshConnection(&template.SSH)
	workspace, err := WorkspaceFor(&TargetsTargetTemplate{Kind: TargetsTargetTemplateSshBare, SSH: &ssh, WorkspacePrefix: template.WorkspacePrefix}, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	runtime := TargetRuntimeSettingsFromTemplate(template)
	backend, err := TargetsTargetLocatorFromRecordedTarget(RecordedTarget{
		Locator: TargetLocatorSshBare{Host: "box.test", Workspace: workspace}, Runtime: &runtime, SessionID: sessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := `\srv/` + sessionID; workspace != want || backend.Workspace != want {
		t.Fatalf("created at %q and read as %q, want %q", workspace, backend.Workspace, want)
	}
}
