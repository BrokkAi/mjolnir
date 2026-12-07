// Port of mj-controller/src/migrate/preflight.rs.

// Read-only host migration inventory and safety checks.

package controller

import (
	"net"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type ClassifiedEntry struct {
	Path           string
	Classification core.Classification
	SizeBytes      uint64
}

type HomeCopy struct {
	Source      string
	Destination string
	// Single credential files are dereferenced and copied as regular mode-0600
	// files so links into uncopied directories or A paths cannot dangle on B.
	Private bool
}

type Ec2Resource struct {
	InstanceID string
	Region     string
	AwsProfile *string
}

type MigrationPreflight struct {
	Preconditions store.MigrationPreconditions
	Inventory     store.StoreMigrationInventory
	DataEntries   []ClassifiedEntry
	ConfigEntries []ClassifiedEntry
	HomeCopies    []HomeCopy
	Warnings      []string
	SessionwikiDb string
	EC2Resources  []Ec2Resource
	// Credential files inside the configuration directory (relative to it)
	// that are symlinks on the source. The transfer sends their dereferenced
	// contents as regular mode-0600 files, so no link dangles on the destination.
	DereferenceConfigPaths map[string]struct{}
}

// `destination_exists` runs on B (for example over the already established
// SSH connection). It must check the path itself, including dangling symlinks.
// The caller must run this filesystem scan and remote probes in a supervised
// background task, away from UI event and render loops.
func InspectPreflight(connection *store.Connection, config *core.Config, oldDataRoot string, oldConfigRoot string, oldHome string, newHome string, newDataRoot string, newConfigRoot string, sourceHost string, destinationExists func(string) (bool, error)) (MigrationPreflight, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs inspect_preflight")
}

// Nested in `inspect_preflight` in Rust.
func inspectPreflightCollectEnvRefs(value any, names map[string]struct{}) {
	panic("unported: mj-controller/src/migrate/preflight.rs inspect_preflight::collect_env_refs")
}

// Nested in `inspect_preflight` in Rust.
func inspectPreflightCollectGoPaths(value any, paths map[string]struct{}) {
	panic("unported: mj-controller/src/migrate/preflight.rs inspect_preflight::collect_go_paths")
}

func noteSymlinkedConfigCredential(source string, relative string, paths map[string]struct{}) error {
	panic("unported: mj-controller/src/migrate/preflight.rs note_symlinked_config_credential")
}

func exists(path string) (bool, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs exists")
}

// Follow links: private copies require an existing regular-file target.
func credentialFileExists(path string) (bool, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs credential_file_exists")
}

func checkDestination(path string, probe func(string) (bool, error), checked map[string]struct{}) error {
	panic("unported: mj-controller/src/migrate/preflight.rs check_destination")
}

func planExtraHomeFile(source string, oldHome string, newHome string, probe func(string) (bool, error), checked map[string]struct{}, copies *[]HomeCopy, warnings *[]string) error {
	panic("unported: mj-controller/src/migrate/preflight.rs plan_extra_home_file")
}

// An inventory failure names the path: the person has to find and fix it,
// and a bare "Permission denied" does not say where.
func inventoryError(action string, path string, errorArg error) error {
	panic("unported: mj-controller/src/migrate/preflight.rs inventory_error")
}

func treeSize(path string) (uint64, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs tree_size")
}

func inventoryLayout(root string, data bool) ([]ClassifiedEntry, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs inventory_layout")
}

// Nested in `inventory_layout` in Rust.
func inventoryLayoutVisit(root string, path string, data bool, output *[]ClassifiedEntry) error {
	panic("unported: mj-controller/src/migrate/preflight.rs inventory_layout::visit")
}

func inspectEC2Resources(configRoot string) ([]Ec2Resource, []string, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs inspect_ec2_resources")
}

type Ec2IngressCheck struct {
	InstanceID       string
	SecurityGroupIDs []string
	Admitted         bool
	AuthorizedGroup  *string
}

// Inspect ingress for B's IPv4, optionally authorizing one source group.
// The caller must obtain the user's explicit choice before setting `authorize`.
func CheckEC2Ingress(clientArg *AwsCliEc2Client, resource *Ec2Resource, destinationIP net.IP, authorize bool) (Ec2IngressCheck, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs check_ec2_ingress")
}

func cidrContains(cidr string, ip net.IP) (bool, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs cidr_contains")
}

// Check a destination path without following its final symlink.
func DestinationPathExists(executor core.CommandExecutor, destination *core.SshTarget, path string) (bool, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs destination_path_exists")
}

// From B, verify its effective SSH configuration can reach A, the expected
// store identity is present, and the container engines still exist on A.
func ProbeSourceFromDestination(executor core.CommandExecutor, destination *core.SshTarget, source *core.SshTarget, sourceDataRoot string, expectedIdentity string, engines []string) (string, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs probe_source_from_destination")
}

// The same probe, run by B itself: `executor` runs on B, so `ssh` there uses
// B's own OpenSSH configuration and keys.
func ProbeSourceDirectly(executor core.CommandExecutor, source *core.SshTarget, sourceDataRoot string, expectedIdentity string, engines []string, readOnly bool) (string, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs probe_source_directly")
}

func sourceProbeArguments(sourceDataRoot string, expectedIdentity string, engines []string) ([]string, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs source_probe_arguments")
}

// Probe a third host with the SSH configuration and credentials effective on B.
func ProbeThirdHostFromDestination(executor core.CommandExecutor, destination *core.SshTarget, thirdHost *core.SshTarget) error {
	panic("unported: mj-controller/src/migrate/preflight.rs probe_third_host_from_destination")
}

// The third-host probe, run by B itself.
func ProbeThirdHostDirectly(executor core.CommandExecutor, thirdHost *core.SshTarget, readOnly bool) error {
	panic("unported: mj-controller/src/migrate/preflight.rs probe_third_host_directly")
}

func batchModeCommand(target *core.SshTarget, arguments []string, readOnly bool) core.CommandSpec {
	panic("unported: mj-controller/src/migrate/preflight.rs batch_mode_command")
}

func probeSSHDirectly(executor core.CommandExecutor, target *core.SshTarget, arguments []string, readOnly bool) ([]byte, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs probe_ssh_directly")
}

func probeNestedSSH(executor core.CommandExecutor, destination *core.SshTarget, target *core.SshTarget, arguments []string) ([]byte, error) {
	panic("unported: mj-controller/src/migrate/preflight.rs probe_nested_ssh")
}
