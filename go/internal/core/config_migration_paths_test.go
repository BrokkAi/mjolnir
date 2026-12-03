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
		"UserKnownHostsFile=/old/.ssh/known_hosts",
		"-oUserKnownHostsFile=/old/config/ec2/host/known_hosts",
	}
	if got, want := ExtractSSHIdentityArgPaths(args), []string{"/old/.ssh/key", "/old/.ssh/second", "~/.ssh/tilde"}; !slices.Equal(got, want) {
		t.Fatalf("%q, want %q", got, want)
	}
	RelocateSSHArgs(args, "/old/config", "/new/config", "/old", "/new")
	if want := []string{
		"-i",
		"/new/.ssh/key",
		"-i/new/.ssh/second",
		"-i~/.ssh/tilde",
		"UserKnownHostsFile=/old/.ssh/known_hosts",
		"-oUserKnownHostsFile=/new/config/ec2/host/known_hosts",
	}; !slices.Equal(args, want) {
		t.Fatalf("%q, want %q", args, want)
	}
	configKey := "/old/config/private/key"
	RelocateSSHIdentityPath(&configKey, "/old/config", "/new/config", "/old", "/new")
	if !PathEqual(configKey, "/old/config/private/key") {
		t.Fatal(configKey)
	}
}
