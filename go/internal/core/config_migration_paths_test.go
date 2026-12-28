// Port of the tests in mj-core/src/config/migration_paths.rs.

package core

import (
	"slices"
	"testing"
)

func TestSSHPathsRelocateIdentitiesWithoutMovingUnrelatedKnownHosts(t *testing.T) {
	args := []string{
		"-i",
		"/old/.ssh/key",
		"-i/old/.ssh/second",
		"-i~/.ssh/tilde",
		"-o",
		"IdentityFile=/old/.ssh/opt_key",
		"-oIdentityFile=/old/.ssh/attached_key",
		"-i/old/config/keys/id_ed25519",
		"-i/old/config/instances/other/key",
		"UserKnownHostsFile=/old/.ssh/known_hosts",
		"-oUserKnownHostsFile=/old/config/ec2/host/known_hosts",
	}
	if got, want := ExtractSSHIdentityArgPaths(args), []string{
		"/old/.ssh/key",
		"/old/.ssh/second",
		"~/.ssh/tilde",
		"/old/.ssh/opt_key",
		"/old/.ssh/attached_key",
		"/old/config/keys/id_ed25519",
		"/old/config/instances/other/key",
	}; !slices.Equal(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
	paths := MigrationPaths{OldConfig: "/old/config", NewConfig: "/new/config", OldHome: "/old", NewHome: "/new"}
	paths.RelocateSSHArgs(args)
	if want := []string{
		"-i",
		"/new/.ssh/key",
		"-i/new/.ssh/second",
		"-i~/.ssh/tilde",
		"-o",
		"IdentityFile=/new/.ssh/opt_key",
		"-oIdentityFile=/new/.ssh/attached_key",
		"-i/new/config/keys/id_ed25519",
		"-i/new/config/instances/other/key",
		"UserKnownHostsFile=/old/.ssh/known_hosts",
		"-oUserKnownHostsFile=/new/config/ec2/host/known_hosts",
	}; !slices.Equal(args, want) {
		t.Fatalf("%q, want %q", args, want)
	}
	configKey := "/old/config/private/key"
	paths.RelocateSSHIdentityPath(&configKey)
	if !PathEqual(configKey, "/new/config/private/key") {
		t.Fatal(configKey)
	}
}

func TestSharedMigrationPathsRespectScopes(t *testing.T) {
	paths := MigrationPaths{OldConfig: "/config", ConfigAlias: "/old/data", NewConfig: "/dest", OldHome: "/old", NewHome: "/new"}
	args := []string{"-i/old/data/key", "IdentityFile=/config/key", "-i/old/database/key", "-i/old/data/instances/other/key", "UserKnownHostsFile=/old/data/hosts", "-oUserKnownHostsFile=/old/data/ec2/hosts"}
	paths.RelocateSSHArgs(args)
	want := []string{"-i/dest/key", "IdentityFile=/dest/key", "-i/new/database/key", "-i/new/data/instances/other/key", "UserKnownHostsFile=/old/data/hosts", "-oUserKnownHostsFile=/dest/ec2/hosts"}
	if !slices.Equal(args, want) {
		t.Fatalf("got %q, want %q", args, want)
	}
	if _, ok := ConfigRelativeCredential("/old/data/../key", paths.OldConfig, paths.ConfigAlias); ok {
		t.Fatal("accepted path outside shared root")
	}
}
