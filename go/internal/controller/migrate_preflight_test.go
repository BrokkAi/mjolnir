// Port of the `#[cfg(test)]` module of mj-controller/src/migrate/preflight.rs.

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

func TestPreflightCopiesCompleteUnmanagedHomesAndRefusesCollisions(t *testing.T) {
	root := t.TempDir()
	oldHome := filepath.Join(root, "old-home")
	newHome := filepath.Join(root, "new-home")
	oldData := filepath.Join(root, "old-data")
	oldConfig := filepath.Join(oldHome, ".config/mjolnir")
	newData := filepath.Join(root, "new-data")
	newConfig := filepath.Join(newHome, ".config/mjolnir")
	profileHome := filepath.Join(oldHome, ".codex-personal")
	requireNoError(t, os.MkdirAll(filepath.Join(profileHome, "skills/.system"), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(profileHome, "auth.json"), []byte(`{"refresh_token":"keep"}`), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(profileHome, "skills/.system/owned"), []byte("owned"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(profileHome, "history.jsonl"), []byte("history"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(profileHome, "custom-user-file"), []byte("custom"), 0o666))
	opencodeHome := filepath.Join(oldHome, ".opencode-personal")
	requireNoError(t, os.MkdirAll(filepath.Join(opencodeHome, ".data/opencode"), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(opencodeHome, ".data/opencode/auth.json"), []byte("auth"), 0o666))
	requireNoError(t, os.MkdirAll(filepath.Join(oldHome, ".secrets"), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(oldHome, ".secrets/token"), []byte("private"), 0o666))
	requireNoError(t, os.MkdirAll(filepath.Join(oldData, "sessions/one"), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(oldData, "sessions/one/attachments.deleted"), nil, 0o666))
	project := filepath.Join(root, "project")
	requireNoError(t, os.MkdirAll(project, 0o777))
	session := store.TestSession("one", "project")
	session.ProjectDirectory = &project
	session.Checkpoint = nil
	dbPath := filepath.Join(oldData, "mj.sqlite3")
	requireNoError(t, store.SaveSessionTo(dbPath, &session))
	connection, err := store.OpenConnection(dbPath)
	requireNoError(t, err)
	defer connection.Close()
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{
		"personal": core.NewHarnessProfile(core.HarnessKindCodex, profileHome),
		"shared":   core.NewHarnessProfile(core.HarnessKindCodex, profileHome),
		"opencode": core.NewHarnessProfile(core.HarnessKindOpenCode, opencodeHome),
		"missing":  core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(oldHome, "missing")),
		"managed":  core.NewHarnessProfile(core.HarnessKindCodex, core.HarnessKindCodex.ManagedProfileHomeIn(oldConfig, "managed")),
	}
	token := filepath.Join(oldHome, ".secrets/token")
	config.Github.SessionTokenPath = &token
	inspect := func() (MigrationPreflight, error) {
		return InspectPreflight(connection, &config, oldData, oldConfig, oldHome, newHome, HelloAck{DataDir: newData, ConfigDir: newConfig}, "192.0.2.1", false,
			func(path string) (bool, error) {
				_, err := os.Lstat(path)
				return err == nil, nil
			})
	}
	preflight, err := inspect()
	requireNoError(t, err)
	if len(preflight.Preconditions.Blockers) != 0 {
		t.Fatalf("blockers = %q", preflight.Preconditions.Blockers)
	}
	if !slices.ContainsFunc(preflight.DataEntries, func(entry ClassifiedEntry) bool {
		return core.PathEqual(entry.Path, "sessions/one/attachments.deleted") &&
			entry.Classification == core.Classification{Kind: core.ClassificationKnown, Action: core.MigrateActionCopy}
	}) {
		t.Fatalf("data entries = %+v", preflight.DataEntries)
	}
	count := 0
	for _, entry := range preflight.HomeCopies {
		if entry.Source == profileHome {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("copies of the profile home = %d, want 1", count)
	}
	if !slices.ContainsFunc(preflight.HomeCopies, func(entry HomeCopy) bool { return entry.Source == opencodeHome }) {
		t.Fatal("the OpenCode home is not copied")
	}
	if slices.ContainsFunc(preflight.HomeCopies, func(entry HomeCopy) bool {
		return core.PathStartsWith(entry.Source, opencodeHome) && entry.Source != opencodeHome
	}) {
		t.Fatal("a path inside the OpenCode home is copied separately")
	}
	for _, file := range []string{"history.jsonl", "custom-user-file", "skills/.system/owned"} {
		if _, err := os.Stat(filepath.Join(profileHome, file)); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(preflight.HomeCopies, func(copy HomeCopy) bool {
			return core.PathStartsWith(filepath.Join(profileHome, file), copy.Source)
		}) {
			t.Fatalf("%s is not under a copied home", file)
		}
	}
	if !slices.ContainsFunc(preflight.Warnings, func(warning string) bool {
		return strings.Contains(warning, "home does not exist on source")
	}) {
		t.Fatalf("warnings = %q", preflight.Warnings)
	}
	if !slices.ContainsFunc(preflight.HomeCopies, func(entry HomeCopy) bool {
		return entry.Destination == filepath.Join(newHome, ".secrets/token") && entry.Private
	}) {
		t.Fatalf("home copies = %+v", preflight.HomeCopies)
	}
	if !slices.ContainsFunc(preflight.HomeCopies, func(entry HomeCopy) bool { return entry.Source == profileHome }) {
		t.Fatal("the profile home is not copied")
	}
	if !slices.ContainsFunc(preflight.Warnings, func(warning string) bool { return strings.Contains(warning, "IP literal") }) {
		t.Fatalf("warnings = %q", preflight.Warnings)
	}
	requireNoError(t, os.MkdirAll(filepath.Join(newHome, ".codex-personal"), 0o777))
	_, err = inspect()
	requireErrorContains(t, err, "destination path already exists")
	requireNoError(t, os.Remove(filepath.Join(newHome, ".codex-personal")))
	resource := filepath.Join(oldConfig, "ec2/operation/resources.json")
	requireNoError(t, os.MkdirAll(filepath.Dir(resource), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(oldConfig, "ec2", core.Ec2OwnerFile), []byte(filepath.Join(oldData, "mj.sqlite3")), 0o600))
	requireNoError(t, os.WriteFile(filepath.Join(oldConfig, "ec2", core.Ec2OwnerLockFile), nil, 0o600))
	requireNoError(t, os.WriteFile(resource, []byte(`{"state":"cleaned_up"}`), 0o666))
	preflight, err = inspect()
	requireNoError(t, err)
	for _, want := range []struct {
		path   string
		action core.MigrateAction
	}{
		{"ec2/operation", core.MigrateActionCopy},
		{"ec2/" + core.Ec2OwnerFile, core.MigrateActionSkip},
		{"ec2/" + core.Ec2OwnerLockFile, core.MigrateActionSkip},
	} {
		if !slices.ContainsFunc(preflight.ConfigEntries, func(entry ClassifiedEntry) bool {
			return core.PathEqual(entry.Path, want.path) &&
				entry.Classification == core.Classification{Kind: core.ClassificationKnown, Action: want.action}
		}) {
			t.Fatalf("config entries = %+v, missing %s (%v)", preflight.ConfigEntries, want.path, want.action)
		}
	}
	requireNoError(t, os.WriteFile(resource, []byte(`{"state":"preparing"}`), 0o666))
	_, err = inspect()
	requireErrorContains(t, err, "preparation is unfinished")
	requireNoError(t, os.WriteFile(resource, []byte("{"), 0o666))
	_, err = inspect()
	requireErrorContains(t, err, "parse EC2 resource record")
}

func TestPreflightRequiresExternalCredentialsAndCopiesHomeSSHIdentities(t *testing.T) {
	root := t.TempDir()
	oldHome := filepath.Join(root, "home-a")
	newHome := filepath.Join(root, "home-b")
	data := filepath.Join(root, "data")
	requireNoError(t, os.MkdirAll(filepath.Join(oldHome, ".ssh"), 0o777))
	requireNoError(t, os.MkdirAll(data, 0o777))
	for _, key := range []string{"id", "other", "tilde"} {
		requireNoError(t, os.WriteFile(filepath.Join(oldHome, ".ssh", key), []byte("key"), 0o666))
	}
	db := filepath.Join(data, "mj.sqlite3")
	recorded := store.TestSession("one", "project")
	recorded.Target = core.TargetLocatorSshBare{Host: "historical", Workspace: "/work/one", WorkerID: nil}
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtimeSettings.Kind = "ssh-bare"
	missingHistorical := filepath.Join(oldHome, ".ssh/missing-historical")
	runtimeSettings.Connection = core.TargetConnectionSsh{SSH: core.SshConnection{
		Host:         "historical",
		User:         nil,
		IdentityFile: &missingHistorical,
		ExtraArgs:    []string{"-i", filepath.Join(root, "outside/missing-historical")},
	}}
	recorded.TargetRuntime = &runtimeSettings
	requireNoError(t, store.SaveSessionTo(db, &recorded))
	connection, err := store.OpenConnection(db)
	requireNoError(t, err)
	defer connection.Close()
	external := filepath.Join(root, "outside")
	config := core.DefaultConfig()
	inspect := func(config *core.Config, destinationPresent bool) (MigrationPreflight, error) {
		return InspectPreflight(connection, config, data, filepath.Join(oldHome, "config"), oldHome, newHome,
			HelloAck{DataDir: filepath.Join(root, "new-data"), ConfigDir: filepath.Join(newHome, "config")}, "source", false,
			func(path string) (bool, error) {
				return destinationPresent && core.PathStartsWith(path, external), nil
			})
	}
	hasWarning := func(preflight MigrationPreflight, text string) bool {
		return slices.ContainsFunc(preflight.Warnings, func(warning string) bool { return strings.Contains(warning, text) })
	}
	config.Profiles = map[string]core.HarnessProfile{
		"external": core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(external, "profile")),
	}
	_, err = inspect(&config, false)
	requireErrorContains(t, err, "profile external home is absent")
	preflight, err := inspect(&config, true)
	requireNoError(t, err)
	if !hasWarning(preflight, "outside source HOME") {
		t.Fatalf("warnings = %q", preflight.Warnings)
	}
	config.Profiles = map[string]core.HarnessProfile{}
	externalToken := filepath.Join(external, "token")
	config.Github.SessionTokenPath = &externalToken
	_, err = inspect(&config, false)
	requireErrorContains(t, err, "GitHub session token is absent")
	preflight, err = inspect(&config, true)
	requireNoError(t, err)
	if !hasWarning(preflight, "GitHub session token is outside") {
		t.Fatalf("warnings = %q", preflight.Warnings)
	}
	config.Github.SessionTokenPath = nil
	config.Github.App = &core.GithubAppConfig{
		AppID:              1,
		PrivateKeyPath:     filepath.Join(external, "app"),
		Installations:      nil,
		SessionPermissions: nil,
		TokenPermissions:   nil,
	}
	_, err = inspect(&config, false)
	requireErrorContains(t, err, "GitHub App key is absent")
	preflight, err = inspect(&config, true)
	requireNoError(t, err)
	if !hasWarning(preflight, "GitHub App key is outside") {
		t.Fatalf("warnings = %q", preflight.Warnings)
	}
	config.Github.App = nil
	machine, err := core.NewMachineID("ssh")
	requireNoError(t, err)
	externalKey := filepath.Join(external, "key")
	config.Machines[machine] = core.MachineSsh{
		SSH: core.SshConnection{
			Host:         "host",
			User:         nil,
			IdentityFile: &externalKey,
			ExtraArgs:    nil,
		},
		WorkspacePrefix: ".local/workspaces",
	}
	_, err = inspect(&config, false)
	requireErrorContains(t, err, "configured SSH identity is absent")
	preflight, err = inspect(&config, true)
	requireNoError(t, err)
	if !hasWarning(preflight, "SSH identity outside") {
		t.Fatalf("warnings = %q", preflight.Warnings)
	}
	identity := filepath.Join(oldHome, ".ssh/id")
	config.Machines[machine] = core.MachineSsh{
		SSH: core.SshConnection{
			Host:         "host",
			User:         nil,
			IdentityFile: &identity,
			ExtraArgs:    []string{"-i", filepath.Join(oldHome, ".ssh/other"), "-i~/.ssh/tilde"},
		},
		WorkspacePrefix: ".local/workspaces",
	}
	preflight, err = inspect(&config, false)
	requireNoError(t, err)
	if !hasWarning(preflight, "historical SSH identity does not exist or is not a regular file on source") {
		t.Fatalf("warnings = %q", preflight.Warnings)
	}
	if !hasWarning(preflight, "historical SSH identity is absent on destination") {
		t.Fatalf("warnings = %q", preflight.Warnings)
	}
	for _, key := range []string{"id", "other", "tilde"} {
		if !slices.ContainsFunc(preflight.HomeCopies, func(copy HomeCopy) bool {
			return copy.Private && copy.Source == filepath.Join(oldHome, ".ssh", key) &&
				copy.Destination == filepath.Join(newHome, ".ssh", key)
		}) {
			t.Fatalf("no private copy of %s in %+v", key, preflight.HomeCopies)
		}
	}
	_, err = InspectPreflight(connection, &config, data, filepath.Join(oldHome, "config"), oldHome, newHome,
		HelloAck{DataDir: filepath.Join(root, "new-data"), ConfigDir: filepath.Join(newHome, "config")}, "source", false,
		func(path string) (bool, error) { return path == filepath.Join(newHome, ".ssh/id"), nil })
	requireErrorContains(t, err, "destination path already exists")
	missingToken := filepath.Join(oldHome, "missing-token")
	config.Github.SessionTokenPath = &missingToken
	_, err = inspect(&config, false)
	requireErrorContains(t, err, "does not exist or is not a regular file on source")
}

func TestPreflightFollowsCredentialSymlinksAndDistinguishesNestedConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("credential symlinks are Unix only")
	}
	root := t.TempDir()
	oldHome := filepath.Join(root, "old-home")
	newHome := filepath.Join(root, "new-home")
	oldConfig := filepath.Join(oldHome, ".config/mjolnir")
	data := filepath.Join(root, "data")
	requireNoError(t, os.MkdirAll(filepath.Join(oldHome, ".ssh"), 0o777))
	requireNoError(t, os.MkdirAll(filepath.Join(oldHome, "secrets"), 0o777))
	requireNoError(t, os.MkdirAll(data, 0o777))
	target := filepath.Join(oldHome, "secrets/actual")
	requireNoError(t, os.WriteFile(target, []byte("credential"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(oldHome, "secrets/app.pem"), []byte("pem"), 0o666))
	token := filepath.Join(oldHome, "secrets/token")
	identity := filepath.Join(oldHome, ".ssh/key")
	requireNoError(t, os.Symlink(target, token))
	requireNoError(t, os.Symlink(target, identity))
	db := filepath.Join(data, "mj.sqlite3")
	session := store.TestSession("one", "project")
	requireNoError(t, store.SaveSessionTo(db, &session))
	connection, err := store.OpenConnection(db)
	requireNoError(t, err)
	defer connection.Close()
	config := core.DefaultConfig()
	tokenPath := "~/secrets/token"
	config.Github.SessionTokenPath = &tokenPath
	config.Github.App = &core.GithubAppConfig{
		AppID:              1,
		PrivateKeyPath:     "~/secrets/app.pem",
		Installations:      nil,
		SessionPermissions: nil,
		TokenPermissions:   nil,
	}
	machine, err := core.NewMachineID("ssh")
	requireNoError(t, err)
	setIdentity := func(path string) {
		config.Machines[machine] = core.MachineSsh{
			SSH: core.SshConnection{
				Host:         "remote",
				User:         nil,
				IdentityFile: &path,
				ExtraArgs:    nil,
			},
			WorkspacePrefix: ".local/workspaces",
		}
	}
	setIdentity(identity)
	inspect := func(config *core.Config) (MigrationPreflight, error) {
		return InspectPreflight(connection, config, data, oldConfig, oldHome, newHome,
			HelloAck{DataDir: filepath.Join(root, "new-data"), ConfigDir: filepath.Join(newHome, "config")}, "source", false,
			func(string) (bool, error) { return false, nil })
	}
	preflight, err := inspect(&config)
	requireNoError(t, err)
	for _, expected := range []struct{ source, destination string }{
		{token, filepath.Join(newHome, "secrets/token")},
		{filepath.Join(oldHome, "secrets/app.pem"), filepath.Join(newHome, "secrets/app.pem")},
		{identity, filepath.Join(newHome, ".ssh/key")},
	} {
		if !slices.ContainsFunc(preflight.HomeCopies, func(entry HomeCopy) bool {
			return entry.Source == expected.source && entry.Destination == expected.destination && entry.Private
		}) {
			t.Fatalf("no private copy of %s to %s in %+v", expected.source, expected.destination, preflight.HomeCopies)
		}
	}
	requireNoError(t, os.Remove(token))
	requireNoError(t, os.Symlink(filepath.Join(oldHome, "missing"), token))
	_, err = inspect(&config)
	requireErrorContains(t, err, "GitHub session token")
	config.Github.SessionTokenPath = nil
	requireNoError(t, os.Remove(identity))
	requireNoError(t, os.Symlink(filepath.Join(oldHome, "missing"), identity))
	_, err = inspect(&config)
	requireErrorContains(t, err, "configured SSH identity")
	configKey := filepath.Join(oldConfig, "keys/id")
	setIdentity(configKey)
	_, err = inspect(&config)
	requireErrorContains(t, err, "configured SSH identity")
	requireNoError(t, os.MkdirAll(filepath.Dir(configKey), 0o777))
	requireNoError(t, os.WriteFile(configKey, []byte("key"), 0o666))
	preflight, err = inspect(&config)
	requireNoError(t, err)
	if slices.ContainsFunc(preflight.HomeCopies, func(copy HomeCopy) bool { return copy.Source == configKey }) {
		t.Fatalf("a key inside the configuration directory is copied separately: %+v", preflight.HomeCopies)
	}
	nestedKey := filepath.Join(oldConfig, "instances/other/key")
	requireNoError(t, os.MkdirAll(filepath.Dir(nestedKey), 0o777))
	requireNoError(t, os.WriteFile(nestedKey, []byte("nested"), 0o666))
	setIdentity(nestedKey)
	preflight, err = inspect(&config)
	requireNoError(t, err)
	if !slices.ContainsFunc(preflight.HomeCopies, func(copy HomeCopy) bool { return copy.Source == nestedKey && copy.Private }) {
		t.Fatalf("home copies = %+v", preflight.HomeCopies)
	}
	setIdentity(filepath.Join(oldHome, ".ssh"))
	_, err = inspect(&config)
	requireErrorContains(t, err, "not a regular file")
	// A credential symlink inside the config root is sent dereferenced.
	linkedKey := filepath.Join(oldConfig, "keys/linked")
	requireNoError(t, os.Symlink(target, linkedKey))
	setIdentity(linkedKey)
	idPath := filepath.Join(oldConfig, "keys/id")
	config.Github.SessionTokenPath = &idPath
	preflight, err = inspect(&config)
	requireNoError(t, err)
	if !maps.Equal(preflight.RequiredFiles, map[scanKey]struct{}{{TransferScopeConfig, "keys/linked"}: {}, {TransferScopeConfig, "keys/id"}: {}}) {
		t.Fatalf("required files = %v", preflight.RequiredFiles)
	}
	// `$HOME/../shared` starts with the home path but is outside it.
	escaped := core.PathPush(oldHome, "../shared-credential")
	requireNoError(t, os.WriteFile(filepath.Join(root, "shared-credential"), []byte("shared"), 0o666))
	setIdentity(escaped)
	// Outside HOME means it must already exist on B, not be copied under B's HOME.
	_, err = inspect(&config)
	requireErrorContains(t, err, "configured SSH identity is absent on destination")
}

func TestExternalNestedProfileDataMustExistAtDestination(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "external/data")
	checked := map[string]struct{}{}
	var copies []HomeCopy
	var warnings []string
	err := planExtraHomeFile(data, filepath.Join(root, "home"), filepath.Join(root, "new-home"),
		func(string) (bool, error) { return false, nil }, checked, &copies, &warnings)
	requireErrorContains(t, err, "absent on destination")
	err = planExtraHomeFile(data, filepath.Join(root, "home"), filepath.Join(root, "new-home"),
		func(string) (bool, error) { return true, nil }, checked, &copies, &warnings)
	requireNoError(t, err)
	if !slices.ContainsFunc(warnings, func(warning string) bool { return strings.Contains(warning, "outside source HOME") }) {
		t.Fatalf("warnings = %q", warnings)
	}
}

func TestPreflightDetectsConfiguredRemoteTemplateWithLocalHistory(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	requireNoError(t, os.MkdirAll(data, 0o777))
	path := filepath.Join(data, "mj.sqlite3")
	session := store.TestSession("one", "project")
	requireNoError(t, store.SaveSessionTo(path, &session))
	connection, err := store.OpenConnection(path)
	requireNoError(t, err)
	defer connection.Close()
	_, err = connection.Exec("INSERT INTO project_discovery_changes(session_id,target_template_id) VALUES ('deleted','local')")
	requireNoError(t, err)
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateSshBare{
		SSH: core.SshConnection{
			Host:         "remote",
			User:         nil,
			IdentityFile: nil,
			ExtraArgs:    nil,
		},
		Permissions:     core.PermissionModeGuardian,
		WorkspacePrefix: ".local/workspaces",
	}
	inspect := func() (MigrationPreflight, error) {
		return InspectPreflight(connection, &config, data, filepath.Join(root, "old-config"), filepath.Join(root, "old-home"),
			filepath.Join(root, "new-home"), HelloAck{DataDir: filepath.Join(root, "new-data"), ConfigDir: filepath.Join(root, "new-config")}, "source", false,
			func(string) (bool, error) { return false, nil })
	}
	blocked := func(result MigrationPreflight) bool {
		return slices.ContainsFunc(result.Preconditions.Blockers, func(item string) bool {
			return strings.Contains(item, "ambiguous historical template")
		})
	}
	result, err := inspect()
	requireNoError(t, err)
	if _, ok := result.Inventory.RemoteTemplateIDs["local"]; !ok {
		t.Fatalf("remote template IDs = %v", result.Inventory.RemoteTemplateIDs)
	}
	if !blocked(result) {
		t.Fatalf("blockers = %q", result.Preconditions.Blockers)
	}
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	result, err = inspect()
	requireNoError(t, err)
	if !blocked(result) {
		t.Fatalf("blockers = %q", result.Preconditions.Blockers)
	}
}

func TestPreflightDoesNotWalkLocalWorkerOrNestedStoreTrees(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory modes are Unix only")
	}
	root := t.TempDir()
	data := filepath.Join(root, "data")
	worker := filepath.Join(data, "workers/live-session/work")
	nested := filepath.Join(data, "instances/other")
	requireNoError(t, os.MkdirAll(worker, 0o777))
	requireNoError(t, os.MkdirAll(nested, 0o777))
	requireNoError(t, os.Chmod(worker, 0o000))
	requireNoError(t, os.Chmod(nested, 0o000))
	db := filepath.Join(data, "mj.sqlite3")
	session := store.TestSession("one", "project")
	requireNoError(t, store.SaveSessionTo(db, &session))
	connection, err := store.OpenConnection(db)
	requireNoError(t, err)
	defer connection.Close()
	config := core.DefaultConfig()
	result, inspectErr := InspectPreflight(connection, &config, data, filepath.Join(root, "config"), filepath.Join(root, "oldhome"),
		filepath.Join(root, "newhome"), HelloAck{DataDir: filepath.Join(root, "newdata"), ConfigDir: filepath.Join(root, "newconfig")}, "source", false,
		func(string) (bool, error) { return false, nil })
	requireNoError(t, os.Chmod(worker, 0o700))
	requireNoError(t, os.Chmod(nested, 0o700))
	requireNoError(t, inspectErr)
	for _, path := range []string{"workers/live-session", "instances"} {
		index := slices.IndexFunc(result.DataEntries, func(entry ClassifiedEntry) bool { return entry.Path == path })
		if index < 0 {
			t.Fatalf("no entry for %s in %+v", path, result.DataEntries)
		}
		if size := result.DataEntries[index].SizeBytes; size != 0 {
			t.Fatalf("%s size = %d, want 0", path, size)
		}
	}
}

type ingressSDKFixture struct {
	calls        []*ec2.AuthorizeSecurityGroupIngressInput
	authorizeErr error
}

func (f *ingressSDKFixture) AuthorizeSecurityGroupIngress(_ context.Context, in *ec2.AuthorizeSecurityGroupIngressInput, _ ...func(*ec2.Options)) (*ec2.AuthorizeSecurityGroupIngressOutput, error) {
	f.calls = append(f.calls, in)
	return &ec2.AuthorizeSecurityGroupIngressOutput{}, f.authorizeErr
}
func (*ingressSDKFixture) RevokeSecurityGroupIngress(context.Context, *ec2.RevokeSecurityGroupIngressInput, ...func(*ec2.Options)) (*ec2.RevokeSecurityGroupIngressOutput, error) {
	return &ec2.RevokeSecurityGroupIngressOutput{}, nil
}
func (*ingressSDKFixture) DescribeInstances(context.Context, *ec2.DescribeInstancesInput, ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	return &ec2.DescribeInstancesOutput{Reservations: []types.Reservation{{Instances: []types.Instance{{SecurityGroups: []types.GroupIdentifier{{GroupId: aws.String("sg-one")}}}}}}}, nil
}
func (*ingressSDKFixture) DescribeSecurityGroups(context.Context, *ec2.DescribeSecurityGroupsInput, ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
	return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: []types.SecurityGroup{{IpPermissions: []types.IpPermission{{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(20), ToPort: aws.Int32(25), IpRanges: []types.IpRange{{CidrIp: aws.String("203.0.113.0/24")}}}}}}}, nil
}

func TestEC2IngressChecksPortRangesAndAuthorizesOnlyWhenRequested(t *testing.T) {
	fixture := &ingressSDKFixture{}
	client := NewAwsEc2Client(context.Background())
	client.newClient = func(region, profile *string) (ec2IngressAPI, error) {
		if aws.ToString(region) != "region" || aws.ToString(profile) != "profile" {
			t.Fatalf("route = %v %v", region, profile)
		}
		return fixture, nil
	}
	profile := "profile"
	resource := Ec2Resource{InstanceID: "i-test", Region: "region", AwsProfile: &profile}
	admitted, err := CheckEC2Ingress(&client, &resource, net.ParseIP("203.0.113.7"), false)
	requireNoError(t, err)
	if !admitted.Admitted {
		t.Fatal("203.0.113.7 is not admitted")
	}
	absent, err := CheckEC2Ingress(&client, &resource, net.ParseIP("192.0.2.7"), false)
	requireNoError(t, err)
	if absent.Admitted || len(fixture.calls) != 0 {
		t.Fatal("unexpected authorization")
	}
	granted, err := CheckEC2Ingress(&client, &resource, net.ParseIP("192.0.2.7"), true)
	requireNoError(t, err)
	if granted.AuthorizedGroup == nil || *granted.AuthorizedGroup != "sg-one" {
		t.Fatalf("authorized group = %v", granted.AuthorizedGroup)
	}
	call := fixture.calls[0]
	if aws.ToString(call.GroupId) != "sg-one" || aws.ToString(call.IpPermissions[0].IpRanges[0].CidrIp) != "192.0.2.7/32" {
		t.Fatalf("authorize call = %+v", call)
	}
	fixture.authorizeErr = serviceFailure(ec2.ServiceID, "AuthorizeSecurityGroupIngress", "InvalidPermission.Duplicate")
	duplicate, err := CheckEC2Ingress(&client, &resource, net.ParseIP("192.0.2.7"), true)
	requireNoError(t, err)
	if !duplicate.Admitted || duplicate.AuthorizedGroup != nil {
		t.Fatalf("duplicate = %+v", duplicate)
	}
}

func TestEC2GrantSDKRulesAndErrorClassification(t *testing.T) {
	fixture := &ingressSDKFixture{}
	client := NewAwsEc2Client(context.Background())
	client.newClient = func(_, _ *string) (ec2IngressAPI, error) { return fixture, nil }
	rules, err := client.DescribeIngressRules("sg-one", nil, nil)
	requireNoError(t, err)
	if len(rules) != 0 {
		t.Fatalf("port range should not be treated as an owned grant: %v", rules)
	}
	for _, tc := range []struct {
		code string
		want any
	}{
		{"InvalidPermission.Duplicate", Ec2ApiErrorDuplicate{}},
		{"InvalidPermission.NotFound", Ec2ApiErrorNotFound{}},
		{"RequestTimeout", Ec2ApiErrorOther{}},
	} {
		err := fmt.Errorf("wrapped: %w", serviceFailure(ec2.ServiceID, "AuthorizeSecurityGroupIngress", tc.code))
		if reflect.TypeOf(classifyEc2Error(err)) != reflect.TypeOf(tc.want) {
			t.Fatalf("%s classified as %T", tc.code, classifyEc2Error(err))
		}
	}
}

func TestEC2GrantSDKWireRequestsAndRawErrors(t *testing.T) {
	var actions []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		actions = append(actions, r.Form.Get("Action"))
		switch r.Form.Get("Action") {
		case "AuthorizeSecurityGroupIngress":
			if r.Form.Get("GroupId") != "sg-test" || r.Form.Get("IpPermissions.1.IpRanges.1.CidrIp") != "192.0.2.1/32" || r.Form.Get("IpPermissions.1.IpRanges.1.Description") != "owned" {
				t.Errorf("authorize form: %v", r.Form)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `<Response><Errors><Error><Code>InvalidPermission.Duplicate</Code><Message>duplicate</Message></Error></Errors><RequestID>r</RequestID></Response>`)
		case "DescribeSecurityGroups":
			_, _ = io.WriteString(w, `<DescribeSecurityGroupsResponse><securityGroupInfo><item><ipPermissions><item><ipProtocol>tcp</ipProtocol><fromPort>22</fromPort><toPort>22</toPort><ipRanges><item><cidrIp>192.0.2.1/32</cidrIp><description>owned</description></item></ipRanges></item></ipPermissions></item></securityGroupInfo></DescribeSecurityGroupsResponse>`)
		default:
			t.Errorf("unexpected action: %v", r.Form)
		}
	}))
	defer server.Close()
	cfg := aws.Config{Region: "test-region", Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
	})}
	sdk := ec2.NewFromConfig(cfg, func(o *ec2.Options) { o.BaseEndpoint = aws.String(server.URL) })
	client := NewAwsEc2Client(context.Background())
	client.newClient = func(_, _ *string) (ec2IngressAPI, error) { return sdk, nil }
	key := Ec2GrantKeySSH("sg-test", "192.0.2.1/32")
	err := client.AuthorizeIngress(&key, &Ec2GrantRoute{}, "owned")
	if !Ec2AwsErrorCode(err, "InvalidPermission.Duplicate") {
		t.Fatalf("expected raw duplicate error, got %v", err)
	}
	rules, err := client.DescribeIngressRules("sg-test", nil, nil)
	requireNoError(t, err)
	if len(rules) != 1 || rules[0].Port != 22 || rules[0].CidrIP != key.CidrIP || aws.ToString(rules[0].Description) != "owned" {
		t.Fatalf("rules = %+v", rules)
	}
	if len(actions) != 2 {
		t.Fatalf("unexpected SDK retries or requests: %v", actions)
	}
}

type blockingIngressSDK struct{}

func (f *blockingIngressSDK) wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New("unexpected live context")
}
func (f *blockingIngressSDK) AuthorizeSecurityGroupIngress(ctx context.Context, _ *ec2.AuthorizeSecurityGroupIngressInput, _ ...func(*ec2.Options)) (*ec2.AuthorizeSecurityGroupIngressOutput, error) {
	return nil, f.wait(ctx)
}
func (f *blockingIngressSDK) RevokeSecurityGroupIngress(ctx context.Context, _ *ec2.RevokeSecurityGroupIngressInput, _ ...func(*ec2.Options)) (*ec2.RevokeSecurityGroupIngressOutput, error) {
	return nil, f.wait(ctx)
}
func (f *blockingIngressSDK) DescribeInstances(ctx context.Context, _ *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	return nil, f.wait(ctx)
}
func (f *blockingIngressSDK) DescribeSecurityGroups(ctx context.Context, _ *ec2.DescribeSecurityGroupsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
	return nil, f.wait(ctx)
}

func TestEC2IngressSDKUsesOperationContext(t *testing.T) {
	key := Ec2GrantKeySSH("sg-test", "192.0.2.1/32")
	route := Ec2GrantRoute{}
	tests := map[string]func(*AwsEc2Client) error{
		"authorize":   func(c *AwsEc2Client) error { return c.AuthorizeIngress(&key, &route, "owned") },
		"revoke":      func(c *AwsEc2Client) error { return c.RevokeIngress(&key, &route) },
		"instance":    func(c *AwsEc2Client) error { _, err := c.DescribeInstance("i-test", nil, nil); return err },
		"grant rules": func(c *AwsEc2Client) error { _, err := c.DescribeIngressRules("sg-test", nil, nil); return err },
		"ssh cidrs":   func(c *AwsEc2Client) error { _, err := c.DescribeSSHIngressCidrs("sg-test", nil, nil); return err },
		"migration": func(c *AwsEc2Client) error {
			_, err := CheckEC2Ingress(c, &Ec2Resource{InstanceID: "i-test", Region: "region"}, net.ParseIP("192.0.2.1"), false)
			return err
		},
	}
	for name, call := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			fixture := &blockingIngressSDK{}
			client := NewAwsEc2Client(ctx)
			client.newClient = func(_, _ *string) (ec2IngressAPI, error) { return fixture, nil }
			if err := call(&client); !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want cancellation", err)
			}
		})
	}
}

type cancelAfterAuthorizeClient struct {
	Ec2SecurityGroupClient
	cancel context.CancelFunc
}

func (c cancelAfterAuthorizeClient) AuthorizeIngress(key *Ec2GrantKey, route *Ec2GrantRoute, description string) error {
	err := c.Ec2SecurityGroupClient.AuthorizeIngress(key, route, description)
	c.cancel()
	return err
}

func TestCancelledMoveStillReleasesEC2Grant(t *testing.T) {
	for _, tc := range []struct {
		name, authorization, description string
		wantOutcome                      AcquireOutcome
		wantState                        Ec2GrantState
		wantRevoked                      bool
	}{
		{"after authorization", "success", GrantDescription("daemon"), AcquireOutcomeGranted, "", true},
		{"during authorization owned", "cancel", GrantDescription("daemon"), AcquireOutcomeGranted, "", true},
		{"during authorization external", "cancel", "external", AcquireOutcomeGranted, "", false},
		{"during authorization absent", "cancel", "", AcquireOutcomeFallbackToDaemonStream, Ec2GrantStateRemoving, false},
		{"duplicate owned", "duplicate", GrantDescription("daemon"), AcquireOutcomeGranted, "", true},
		{"duplicate external", "duplicate", "external", AcquireOutcomeGranted, "", false},
		{"duplicate absent", "duplicate", "", AcquireOutcomeFallbackToDaemonStream, Ec2GrantStateInstalling, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var mu sync.Mutex
			var actions []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil {
					t.Error(err)
					return
				}
				action := r.Form.Get("Action")
				mu.Lock()
				actions = append(actions, action)
				mu.Unlock()
				switch action {
				case "AuthorizeSecurityGroupIngress":
					switch tc.authorization {
					case "cancel":
						cancel()
						w.WriteHeader(http.StatusServiceUnavailable)
					case "duplicate":
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `<Response><Errors><Error><Code>InvalidPermission.Duplicate</Code></Error></Errors></Response>`)
					default:
						_, _ = io.WriteString(w, `<AuthorizeSecurityGroupIngressResponse/>`)
					}
				case "DescribeSecurityGroups":
					permission := ""
					if tc.description != "" {
						permission = fmt.Sprintf(`<item><ipProtocol>tcp</ipProtocol><fromPort>22</fromPort><toPort>22</toPort><ipRanges><item><cidrIp>192.0.2.1/32</cidrIp><description>%s</description></item></ipRanges></item>`, tc.description)
					}
					_, _ = fmt.Fprintf(w, `<DescribeSecurityGroupsResponse><securityGroupInfo><item><ipPermissions>%s</ipPermissions></item></securityGroupInfo></DescribeSecurityGroupsResponse>`, permission)
				case "RevokeSecurityGroupIngress":
					_, _ = io.WriteString(w, `<RevokeSecurityGroupIngressResponse/>`)
				default:
					t.Errorf("unexpected action %s", action)
				}
			}))
			defer server.Close()
			cfg := aws.Config{Region: "test-region", Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
			})}
			sdk := ec2.NewFromConfig(cfg, func(o *ec2.Options) { o.BaseEndpoint = aws.String(server.URL) })
			client := newMoveGrantClient(ctx, core.ProcessExecutor{})
			client.newClient = func(_, _ *string) (ec2IngressAPI, error) { return sdk, nil }
			var operationClient Ec2SecurityGroupClient = &client
			if tc.authorization == "duplicate" {
				operationClient = cancelAfterAuthorizeClient{Ec2SecurityGroupClient: &client, cancel: cancel}
			}
			store := NewInMemoryGrantStore()
			manager := NewEc2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient](&store, operationClient, "daemon", DefaultEc2GrantConfig())
			key := Ec2GrantKeySSH("sg-test", "192.0.2.1/32")
			target := NewEc2GrantTarget(key, Ec2GrantRoute{})
			outcome, err := manager.Acquire(&target, "move")
			requireNoError(t, err)
			if outcome != tc.wantOutcome {
				t.Fatalf("acquire: %v, want %v", outcome, tc.wantOutcome)
			}
			cancel()
			if outcome == AcquireOutcomeGranted {
				requireNoError(t, manager.Release(&key, "move"))
			}
			records := store.Snapshot()
			if tc.wantState == "" && len(records) != 0 {
				t.Fatalf("grant remains: %v", records)
			}
			if tc.wantState != "" && (len(records) != 1 || records[key].State != tc.wantState || len(records[key].Users) != 0) {
				t.Fatalf("grant = %v, want %s with no users", records, tc.wantState)
			}
			mu.Lock()
			calls := slices.Clone(actions)
			mu.Unlock()
			if got := slices.Contains(calls, "RevokeSecurityGroupIngress"); got != tc.wantRevoked {
				t.Fatalf("requests = %v, want revoked %v", calls, tc.wantRevoked)
			}
			if tc.authorization != "success" && !slices.Contains(calls, "DescribeSecurityGroups") {
				t.Fatalf("ownership was not checked: %v", calls)
			}
		})
	}
}
