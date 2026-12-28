// Port of the `#[cfg(all(test, unix))] mod tests` and the
// `#[cfg(test)] mod config_migration_tests` of
// mj-controller/src/migrate/rewrite.rs.

package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestCodexDetachmentPreservesTargetAndSkipsSharedProfileDirectory(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	requireNoError(t, os.Mkdir(shared, 0o777))
	original := filepath.Join(shared, "auth.json")
	requireNoError(t, os.WriteFile(original, []byte(`{"token":"secret"}`), 0o666))
	owned := filepath.Join(root, "owned")
	requireNoError(t, os.MkdirAll(filepath.Join(owned, "profile"), 0o777))
	// A login file is a link only where LinkSharedLogin makes one, which it
	// refuses to do on Windows.
	if runtime.GOOS != "windows" {
		requireNoError(t, os.Symlink(original, filepath.Join(owned, "profile/auth.json")))
		detached, err := DetachCodexAuthSymlink(owned)
		requireNoError(t, err)
		if !detached {
			t.Fatal("the login symlink was not detached")
		}
		auth := filepath.Join(owned, "profile/auth.json")
		info, err := os.Lstat(auth)
		requireNoError(t, err)
		if !info.Mode().IsRegular() {
			t.Fatalf("auth.json is %v, want a regular file", info.Mode())
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %o, want 600", info.Mode().Perm())
		}
		got, err := os.ReadFile(auth)
		requireNoError(t, err)
		want, err := os.ReadFile(original)
		requireNoError(t, err)
		if !bytes.Equal(got, want) {
			t.Fatalf("auth.json = %q, want %q", got, want)
		}
	}
	linked := filepath.Join(root, "linked")
	requireNoError(t, os.Mkdir(linked, 0o777))
	requireNoError(t, core.InstallDirectoryLink(shared, filepath.Join(linked, "profile")))
	detached, err := DetachCodexAuthSymlink(linked)
	requireNoError(t, err)
	if detached {
		t.Fatal("a shared profile directory was detached")
	}
	info, err := os.Lstat(filepath.Join(linked, "profile"))
	requireNoError(t, err)
	if !core.ModeIsLink(info.Mode()) {
		t.Fatal("the shared profile directory is no longer a link")
	}
	got, err := os.ReadFile(original)
	requireNoError(t, err)
	if string(got) != `{"token":"secret"}` {
		t.Fatalf("the shared login = %q", got)
	}
}

func configMigrationString(value string) *string { return &value }

func TestStagedConfigRewritesProfileHomesAndEc2PathsWithNativeDaemon(t *testing.T) {
	root := t.TempDir()
	oldHome := filepath.Join(root, "old-home")
	newHome := filepath.Join(root, "new-home")
	oldConfig := filepath.Join(oldHome, ".config/mjolnir")
	newConfig := filepath.Join(newHome, ".config/mjolnir")
	staged := filepath.Join(root, "raw")
	out := filepath.Join(root, "out")
	requireNoError(t, os.MkdirAll(staged, 0o777))
	requireNoError(t, os.MkdirAll(out, 0o777))
	path := filepath.Join(staged, "config.toml")
	output := filepath.Join(out, "config.toml")
	config := core.DefaultConfig()
	config.Profiles["managed"] = core.NewHarnessProfile(core.HarnessKindCodex,
		core.HarnessKindCodex.ManagedProfileHomeIn(oldConfig, "managed"))
	personal := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(oldHome, ".codex-personal"))
	personal.Environment = core.EnvironmentFromSources(map[string]core.EnvironmentValue{
		"API_KEY": core.EnvironmentValueFromSecret{Value: "KEY"},
	})
	config.Profiles["personal"] = personal
	requireNoError(t, os.WriteFile(filepath.Join(staged, "secrets.toml"), []byte("KEY = \"retained-secret\"\n"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(out, "secrets.toml"), []byte("KEY = \"retained-secret\"\n"), 0o666))
	config.Github.SessionTokenPath = configMigrationString("/outside/token")
	enabled := true
	config.Machines[core.MachineID(core.LocalMachineID)] = core.MachineLocal{
		TargetBuildCache: &core.TargetBuildCache{Enabled: &enabled, Directory: configMigrationString("/cache/source")},
	}
	config.Github.App = &core.GithubAppConfig{
		AppID:              1,
		PrivateKeyPath:     filepath.Join(oldHome, ".secrets/app.pem"),
		Installations:      nil,
		SessionPermissions: nil,
		TokenPermissions:   nil,
	}
	config.Daemon.Runtime = core.DaemonRuntimeSsh
	config.Daemon.Host = configMigrationString("source-daemon")
	ec2SSH := core.SshConnection{
		Host:         "ec2-host",
		User:         configMigrationString("user"),
		IdentityFile: configMigrationString(filepath.Join(oldConfig, "ec2/instance/key")),
		ExtraArgs: []string{
			"-o",
			fmt.Sprintf("UserKnownHostsFile=%s", filepath.Join(oldConfig, "ec2/instance/known_hosts")),
		},
	}
	machineID := func(id string) core.MachineID {
		machine, err := core.NewMachineID(id)
		requireNoError(t, err)
		return machine
	}
	config.Machines[machineID("ec2-ssh")] = core.MachineSsh{
		SSH:              ec2SSH,
		WorkspacePrefix:  ".local/share/mjolnir/workspaces",
		TargetBuildCache: nil,
	}
	config.Machines[machineID("ec2-template")] = core.MachineAwsEc2{
		AWSProfile:            configMigrationString("default"),
		Region:                "us-east-1",
		LaunchTemplate:        "lt-test",
		LaunchTemplateVersion: nil,
		SSHUser:               "ubuntu",
		AddressSource:         core.AwsAddressSourcePublicDNS,
		IdentityFile:          configMigrationString(filepath.Join(oldConfig, "ec2/other/key")),
		SSHArgs: []string{fmt.Sprintf("-oUserKnownHostsFile=%s",
			filepath.Join(oldConfig, "ec2/other/known_hosts"))},
	}
	personalSSH := core.SshConnection{
		Host:         "personal-host",
		User:         nil,
		IdentityFile: configMigrationString(filepath.Join(oldHome, ".ssh/id_key")),
		ExtraArgs:    []string{fmt.Sprintf("-i%s", filepath.Join(oldHome, ".ssh/other"))},
	}
	config.Machines[machineID("personal-ssh")] = core.MachineSsh{
		SSH:              ownedSSHConnection(personalSSH),
		WorkspacePrefix:  ".local/share/mjolnir/workspaces",
		TargetBuildCache: nil,
	}
	// A migration carries over a prefix no new session can use (#2303).
	config.Machines[machineID("old-prefix")] = core.MachineSsh{SSH: core.SshConnection{Host: "old-host"}, WorkspacePrefix: "./"}
	personalSSH.Host = "target-host"
	config.Targets["localhost"] = core.TargetTemplateLocalBare{WritablePaths: []string{"~/cache"}}
	config.Targets["personal-ssh-target"] = core.TargetTemplateSshBare{
		SSH:             ownedSSHConnection(personalSSH),
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: ".local/share/mjolnir/workspaces",
	}
	config.Machines[machineID("personal-aws")] = core.MachineAwsEc2{
		AWSProfile:            nil,
		Region:                "us-east-1",
		LaunchTemplate:        "lt-personal",
		LaunchTemplateVersion: nil,
		SSHUser:               "ubuntu",
		AddressSource:         core.AwsAddressSourcePublicDNS,
		IdentityFile:          configMigrationString(filepath.Join(oldHome, ".ssh/aws-key")),
		SSHArgs:               []string{"-i", filepath.Join(oldHome, ".ssh/aws-extra")},
	}
	requireNoError(t, config.SaveTo(path))
	requireNoError(t, os.WriteFile(filepath.Join(staged, "go.json"), []byte(`{"version":2,"default":{"profile_id":"managed","target_id":"localhost","bundle_id":null,"project_directory":null,"create_managed_worktree":null,"additional_mounts":[],"resource_allocation":null},"recent":{"target_id":"podman"},"projects":[]}`), 0o666))
	spec := StagedConfigRewriteSpec{
		OldConfigRoot:   oldConfig,
		NewConfigRoot:   newConfig,
		OldHome:         oldHome,
		NewHome:         newHome,
		SourceMachineID: machineID("source"),
		SourceSSH: core.SshConnection{
			Host:         "source-host",
			User:         nil,
			IdentityFile: configMigrationString(filepath.Join(oldHome, ".ssh/source-key")),
			ExtraArgs:    nil,
		},
		HistoricalLocalTemplates: map[string]map[string]struct{}{
			"localhost":        {"local-bare": {}, "local-docker": {}},
			"retired-template": {"local-bare": {}},
		},
	}
	original, err := os.ReadFile(path)
	requireNoError(t, err)
	goOriginal, err := os.ReadFile(filepath.Join(staged, "go.json"))
	requireNoError(t, err)
	mapping, err := RewriteStagedConfigAndFiles(path, output, &spec)
	requireNoError(t, err)
	first, err := os.ReadFile(output)
	requireNoError(t, err)
	again, err := RewriteStagedConfigAndFiles(path, output, &spec)
	requireNoError(t, err)
	if fmt.Sprint(mapping) != fmt.Sprint(again) {
		t.Fatalf("the mapping changed on a second run: %v then %v", mapping, again)
	}
	second, err := os.ReadFile(output)
	requireNoError(t, err)
	if !bytes.Equal(first, second) {
		t.Fatal("the rewritten configuration changed on a second run")
	}
	afterSource, err := os.ReadFile(path)
	requireNoError(t, err)
	if !bytes.Equal(original, afterSource) {
		t.Fatal("the source configuration was modified")
	}
	afterGo, err := os.ReadFile(filepath.Join(staged, "go.json"))
	requireNoError(t, err)
	if !bytes.Equal(goOriginal, afterGo) {
		t.Fatal("go.json was modified")
	}
	loaded, err := core.ConfigLoadFrom(output)
	requireNoError(t, err)
	reloaded := loaded.WithLocalTargets()
	requireNoError(t, reloaded.Validate())
	if got, want := reloaded.Profiles["managed"].Home, core.HarnessKindCodex.ManagedProfileHomeIn(newConfig, "managed"); got != want {
		t.Fatalf("managed home = %q, want %q", got, want)
	}
	if got, want := reloaded.Profiles["personal"].Home, filepath.Join(newHome, ".codex-personal"); got != want {
		t.Fatalf("personal home = %q, want %q", got, want)
	}
	if reloaded.Github.SessionTokenPath == nil || *reloaded.Github.SessionTokenPath != "/outside/token" {
		t.Fatalf("session token path = %v", reloaded.Github.SessionTokenPath)
	}
	if reloaded.Github.App == nil || reloaded.Github.App.PrivateKeyPath != filepath.Join(newHome, ".secrets/app.pem") {
		t.Fatalf("app = %+v", reloaded.Github.App)
	}
	if got := reloaded.Profiles["personal"].Environment.Resolved(core.ThisMachineOS())["API_KEY"]; got != "retained-secret" {
		t.Fatalf("API_KEY = %q, want retained-secret", got)
	}
	if reloaded.Daemon.Runtime != core.DaemonRuntimeHost {
		t.Fatalf("daemon runtime = %v, want host", reloaded.Daemon.Runtime)
	}
	ssh, ok := reloaded.Machines["ec2-ssh"].(core.MachineSsh)
	if !ok {
		t.Fatal("SSH machine expected")
	}
	if ssh.SSH.IdentityFile == nil || *ssh.SSH.IdentityFile != filepath.Join(newConfig, "ec2/instance/key") {
		t.Fatalf("ec2-ssh identity = %v", ssh.SSH.IdentityFile)
	}
	foundNewConfig := false
	for _, arg := range ssh.SSH.ExtraArgs {
		if strings.Contains(arg, newConfig) {
			foundNewConfig = true
		}
	}
	if !foundNewConfig {
		t.Fatalf("ec2-ssh arguments = %q", ssh.SSH.ExtraArgs)
	}
	ssh, ok = reloaded.Machines["personal-ssh"].(core.MachineSsh)
	if !ok {
		t.Fatal("SSH machine expected")
	}
	if ssh.SSH.IdentityFile == nil || *ssh.SSH.IdentityFile != filepath.Join(newHome, ".ssh/id_key") {
		t.Fatalf("personal-ssh identity = %v", ssh.SSH.IdentityFile)
	}
	// Argument text is compared as a string, so the expected path is joined
	// part by part: the rewrite emits the host's separators throughout.
	wantArg := fmt.Sprintf("-i%s", filepath.Join(newHome, ".ssh", "other"))
	if ssh.SSH.ExtraArgs[0] != wantArg {
		t.Fatalf("personal-ssh argument = %q, want %q", ssh.SSH.ExtraArgs[0], wantArg)
	}
	if old, ok := reloaded.Machines["old-prefix"].(core.MachineSsh); !ok || old.WorkspacePrefix != "./" {
		t.Fatalf("old-prefix = %+v", reloaded.Machines["old-prefix"])
	}
	target, ok := reloaded.Targets["personal-ssh-target"].(core.TargetTemplateSshBare)
	if !ok {
		t.Fatal("SSH target expected")
	}
	if target.SSH.IdentityFile == nil || *target.SSH.IdentityFile != filepath.Join(newHome, ".ssh/id_key") {
		t.Fatalf("personal-ssh-target identity = %v", target.SSH.IdentityFile)
	}
	if target.SSH.ExtraArgs[0] != wantArg {
		t.Fatalf("personal-ssh-target argument = %q, want %q", target.SSH.ExtraArgs[0], wantArg)
	}
	aws, ok := reloaded.Machines["personal-aws"].(core.MachineAwsEc2)
	if !ok {
		t.Fatal("AWS machine expected")
	}
	if aws.IdentityFile == nil || *aws.IdentityFile != filepath.Join(newHome, ".ssh/aws-key") {
		t.Fatalf("personal-aws identity = %v", aws.IdentityFile)
	}
	if aws.SSHArgs[1] != filepath.Join(newHome, ".ssh", "aws-extra") {
		t.Fatalf("personal-aws argument = %q", aws.SSHArgs[1])
	}
	source, ok := reloaded.Machines["source"].(core.MachineSsh)
	if !ok {
		t.Fatal("source machine expected")
	}
	if source.SSH.IdentityFile == nil || *source.SSH.IdentityFile != filepath.Join(oldHome, ".ssh/source-key") {
		t.Fatalf("source identity = %v", source.SSH.IdentityFile)
	}
	if local, present := reloaded.Machines[core.MachineID(core.LocalMachineID)]; present {
		if local, isLocal := local.(core.MachineLocal); !isLocal || local.TargetBuildCache != nil {
			t.Fatalf("local machine = %+v, want no build cache", local)
		}
	}
	// Paths on the source stay with the source, not with the new host.
	if moved, ok := reloaded.Targets["source-bare"].(core.TargetTemplateSshBare); !ok || !slices.Equal(moved.WritablePaths, []string{"~/cache"}) {
		t.Fatalf("source runtime = %+v", reloaded.Targets["source-bare"])
	}
	if local, ok := reloaded.Targets["localhost"].(core.TargetTemplateLocalBare); !ok || len(local.WritablePaths) != 0 {
		t.Fatalf("local runtime = %+v", reloaded.Targets["localhost"])
	}
	if source.TargetBuildCache == nil || source.TargetBuildCache.Directory == nil || *source.TargetBuildCache.Directory != "/cache/source" {
		t.Fatalf("source build cache = %+v", source.TargetBuildCache)
	}
	template, ok := reloaded.Machines["ec2-template"].(core.MachineAwsEc2)
	if !ok {
		t.Fatal("EC2 machine expected")
	}
	if template.IdentityFile == nil || *template.IdentityFile != filepath.Join(newConfig, "ec2/other/key") {
		t.Fatalf("ec2-template identity = %v", template.IdentityFile)
	}
	if !strings.Contains(template.SSHArgs[0], newConfig) {
		t.Fatalf("ec2-template argument = %q", template.SSHArgs[0])
	}
	if mapping["localhost"]["local-bare"] != "source-bare" {
		t.Fatalf("mapping = %v", mapping)
	}
	if mapping["localhost"]["local-docker"] != "source-docker" {
		t.Fatalf("mapping = %v", mapping)
	}
	if mapping["retired-template"]["local-bare"] != "source-bare" {
		t.Fatalf("mapping = %v", mapping)
	}
	goBytes, err := os.ReadFile(filepath.Join(staged, "go.json"))
	requireNoError(t, err)
	var goPreferences map[string]any
	requireNoError(t, json.Unmarshal(goBytes, &goPreferences))
	if goPreferences["default"].(map[string]any)["target_id"] != "localhost" {
		t.Fatalf("go.json default = %v", goPreferences["default"])
	}
	if goPreferences["recent"].(map[string]any)["target_id"] != "podman" {
		t.Fatalf("go.json recent = %v", goPreferences["recent"])
	}
}

func TestMalformedGoPreferencesAreLeftUntouched(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	requireNoError(t, core.DefaultConfig().SaveTo(path))
	before, err := os.ReadFile(path)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, "go.json"), []byte("{"), 0o666))
	sourceMachine, err := core.NewMachineID("source")
	requireNoError(t, err)
	spec := StagedConfigRewriteSpec{
		OldConfigRoot:   filepath.Join(root, "old-config"),
		NewConfigRoot:   filepath.Join(root, "new-config"),
		OldHome:         filepath.Join(root, "old-home"),
		NewHome:         filepath.Join(root, "new-home"),
		SourceMachineID: sourceMachine,
		SourceSSH: core.SshConnection{
			Host:         "source-host",
			User:         nil,
			IdentityFile: nil,
			ExtraArgs:    nil,
		},
		HistoricalLocalTemplates: nil,
	}
	output := filepath.Join(root, "out/config.toml")
	requireNoError(t, os.MkdirAll(filepath.Dir(output), 0o777))
	if _, err := RewriteStagedConfigAndFiles(path, output, &spec); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	requireNoError(t, err)
	if !bytes.Equal(after, before) {
		t.Fatal("the source configuration was modified")
	}
	goPreferences, err := os.ReadFile(filepath.Join(root, "go.json"))
	requireNoError(t, err)
	if string(goPreferences) != "{" {
		t.Fatalf("go.json = %q, want %q", goPreferences, "{")
	}
}

func TestStagedConfigSharedSourceCredentials(t *testing.T) {
	root := t.TempDir()
	oldHome := filepath.Join(root, "old")
	alias := filepath.Join(oldHome, "data")
	newConfig := filepath.Join(root, "new-config")
	spec := StagedConfigRewriteSpec{OldConfigRoot: filepath.Join(root, "config"), configAlias: alias, OldHome: oldHome, NewHome: filepath.Join(root, "new"), NewConfigRoot: newConfig, SourceMachineID: "source", SourceSSH: core.SshConnection{Host: "source-host"}}
	config := core.DefaultConfig()
	config.Github.SessionTokenPath = configMigrationString(filepath.Join(alias, "token"))
	config.Github.App = &core.GithubAppConfig{AppID: 1, PrivateKeyPath: filepath.Join(alias, "app.pem")}
	config.Machines["remote"] = core.MachineSsh{SSH: core.SshConnection{Host: "remote-host", IdentityFile: configMigrationString(filepath.Join(alias, "key"))}, WorkspacePrefix: ".local/share/mjolnir/workspaces"}
	input := filepath.Join(root, "config.toml")
	output := filepath.Join(root, "out.toml")
	requireNoError(t, config.SaveTo(input))
	_, err := RewriteStagedConfigAndFiles(input, output, &spec)
	requireNoError(t, err)
	loaded, err := core.ConfigLoadFrom(output)
	requireNoError(t, err)
	got := loaded.WithLocalTargets()
	if got.Github.SessionTokenPath == nil || *got.Github.SessionTokenPath != filepath.Join(newConfig, "token") || got.Github.App == nil || got.Github.App.PrivateKeyPath != filepath.Join(newConfig, "app.pem") {
		t.Fatalf("GitHub credentials = %+v", got.Github)
	}
	ssh := got.Machines["remote"].(core.MachineSsh).SSH
	if ssh.IdentityFile == nil || *ssh.IdentityFile != filepath.Join(newConfig, "key") {
		t.Fatalf("remote identity = %v", ssh.IdentityFile)
	}
}
