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
	RelocateSSHArgs(args, "/old/config", "/new/config", "/old", "/new")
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
	RelocateSSHIdentityPath(&configKey, "/old/config", "/new/config", "/old", "/new")
	if !PathEqual(configKey, "/new/config/private/key") {
		t.Fatal(configKey)
	}
}
