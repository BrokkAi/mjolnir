// Port of mj-controller/src/migrate/orchestrator.rs.

// Migration orchestration: preflight, streaming, and source cutover.

package controller

import (
	"context"
	"io"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// One `mj migrate` invocation, after argument parsing.
type MigrateOptions struct {
	Destination          string
	SourceHost           *string
	SourceMachineID      *string
	SourceSSHArg         []string
	SSHArg               []string
	DestInstance         *string
	DestDataDir          *string
	DestConfigDir        *string
	RemoteCommand        string
	DryRun               bool
	IncludeLogs          bool
	IncludeSessionwiki   bool
	SkipSessionwiki      bool
	OverwriteSessionwiki bool
	DisconnectLocal      bool
	NoAwsModify          bool
	NoStart              bool
}

// The daemon operations a migration needs from the host command-line
// adapter. The controller owns the cutover, so these hooks keep it from
// depending on `mj-cli`.
type MigrationDaemonControl interface {
	// associated type StartGuard
	DaemonConfiguredForContainer(ctx context.Context) bool
	AcquireStartGuard(ctx context.Context, path string) (any /* Self::StartGuard */, error)
	StopInstanceHolding(ctx context.Context, guard any /* Self::StartGuard */, force bool) (bool, error)
	ConnectOrStartHolding(ctx context.Context, guard any /* Self::StartGuard */) error
}

// The directories where the standard Linux installer puts `mj`, but that
// OpenSSH's non-login `PATH` (`/usr/local/bin:/usr/bin:/bin`) omits.
const installerBinDirs = "$HOME/.cargo/bin:$HOME/.local/bin"

// The remote command line for `mj migrate-receive`.
//
// A bare executable name is resolved by the remote shell, so add the
// installer directories after the session's own `PATH` entries and before
// running the command. The macOS `path_helper`/Homebrew block stays, because
// the receiver may run on a Mac. An explicit path needs no lookup and is
// passed through unchanged.
func MigrationRemoteCommandLine(remoteCommand string, args []string) string {
	panic("unported: mj-controller/src/migrate/orchestrator.rs migration_remote_command_line")
}

// Serve one migration stream on stdin/stdout. The caller supplies the
// destination's daemon-start hook; publication test hooks are reached here.
func RunReceive(startDaemon StartDaemon) error {
	panic("unported: mj-controller/src/migrate/orchestrator.rs run_receive")
}

func bytesToPath(bytesArg []byte) string {
	panic("unported: mj-controller/src/migrate/orchestrator.rs bytes_to_path")
}

func openDb(path string) (*store.Connection, error) {
	panic("unported: mj-controller/src/migrate/orchestrator.rs open_db")
}

func configFingerprint(path string) ([]byte, bool, error) {
	panic("unported: mj-controller/src/migrate/orchestrator.rs config_fingerprint")
}

func copiedSSHCredentials(ssh *core.SshConnection, oldConfig string, oldHome string) (bool, error) {
	panic("unported: mj-controller/src/migrate/orchestrator.rs copied_ssh_credentials")
}

func sshTarget(ssh *core.SshConnection) core.SshTarget {
	panic("unported: mj-controller/src/migrate/orchestrator.rs ssh_target")
}

func templateSets(config *core.Config) (map[string]map[string]struct{}, map[string]struct{}) {
	panic("unported: mj-controller/src/migrate/orchestrator.rs template_sets")
}

func localPlacementRequirements(inventory *store.StoreMigrationInventory) (bool, map[string]struct{}) {
	panic("unported: mj-controller/src/migrate/orchestrator.rs local_placement_requirements")
}

func checkMigrationSpace(label string, available *uint64, staged uint64, required uint64, resuming bool) error {
	panic("unported: mj-controller/src/migrate/orchestrator.rs check_migration_space")
}

func defaultMachineID() (core.MachineID, error) {
	panic("unported: mj-controller/src/migrate/orchestrator.rs default_machine_id")
}

func Run(ctx context.Context, args MigrateOptions, daemon MigrationDaemonControl) error {
	panic("unported: mj-controller/src/migrate/orchestrator.rs run")
}

type probeRequest = struct {
	V0 string
	V1 *sessionruntime.OneshotSender[sessionruntime.Result[bool]]
}

func migrationFenceNote(stageID string) string {
	panic("unported: mj-controller/src/migrate/orchestrator.rs migration_fence_note")
}

type sourceSnapshot struct {
	config              core.Config
	data                core.DataLayout
	configLayout        core.ConfigLayout
	initialConfigSHA256 *[]byte
}

func runStream(ctx context.Context, args *MigrateOptions, source sourceSnapshot, daemon MigrationDaemonControl, destinationSSH string, stream MigrationStream[io.Reader, io.Writer]) error {
	panic("unported: mj-controller/src/migrate/orchestrator.rs run_stream")
}

type hooks[D MigrationDaemonControl] struct {
	daemon              D
	config              core.Config
	data                core.DataLayout
	configLayout        core.ConfigLayout
	initialConfigSHA256 *[]byte
	sourceHost          core.SshConnection
	machineID           core.MachineID
	destinationLabel    string
	localTemplates      map[string]map[string]struct{}
	remoteTemplates     map[string]struct{}
	migrateWiki         bool
	overwriteWiki       bool
	noStart             bool
	disconnectLocal     bool
	probedSource        bool
	probedEngines       map[string]struct{}
	resuming            *store.StoreFenceRecord
	wroteFence          bool
	stoppedDaemon       bool
	startGuard          any /* D::StartGuard */
	storeGuard          *ControllerStoreGuard
	workerRoots         []string
}

// Rust: `CutoverHooks::stop_and_lock`.
func (h *hooks[D]) StopAndLock(ctx context.Context) error {
	panic("unported: mj-controller/src/migrate/orchestrator.rs Hooks::stop_and_lock")
}

// Rust: `CutoverHooks::recheck`.
func (h *hooks[D]) Recheck(ctx context.Context, pinnedUserVersion int64) error {
	panic("unported: mj-controller/src/migrate/orchestrator.rs Hooks::recheck")
}

// Rust: `CutoverHooks::fence`.
func (h *hooks[D]) Fence(ctx context.Context, stageID *string) (store.StoreFenceRecord, error) {
	panic("unported: mj-controller/src/migrate/orchestrator.rs Hooks::fence")
}

// Rust: `CutoverHooks::clear_fence`.
func (h *hooks[D]) ClearFence(ctx context.Context) error {
	panic("unported: mj-controller/src/migrate/orchestrator.rs Hooks::clear_fence")
}

// Rust: `CutoverHooks::build_commit`.
func (h *hooks[D]) BuildCommit(ctx context.Context, fence *store.StoreFenceRecord, destination *HelloAck, homeTargets []HomeTarget) (CommitPublication, error) {
	panic("unported: mj-controller/src/migrate/orchestrator.rs Hooks::build_commit")
}

// Rust: `CutoverHooks::rollback`.
func (h *hooks[D]) Rollback(ctx context.Context) error {
	panic("unported: mj-controller/src/migrate/orchestrator.rs Hooks::rollback")
}

// Rust: `CutoverHooks::activated`.
func (h *hooks[D]) Activated(ctx context.Context, summary *PublicationSummary) error {
	panic("unported: mj-controller/src/migrate/orchestrator.rs Hooks::activated")
}
