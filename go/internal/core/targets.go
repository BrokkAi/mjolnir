// Port of mj-core/src/targets.rs.
//
// Declarative execution plans for Hel session targets.
//
// Plans deliberately contain argv vectors instead of local shell strings. A
// shell is used only at the SSH boundary, where OpenSSH necessarily sends a
// command string; every remotely supplied argument is POSIX-quoted there.

package core

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const SessionLabel = "dev.mj.session"
const ManagedLabel = "dev.mj.managed"
const SessionTag = "dev.mj.session"
const ManagedTag = "dev.mj.managed"

// InstanceLabel records which Mjolnir instance (named `--instance` or
// data-directory fingerprint) created a worker; see InstanceIdentity.
const InstanceLabel = "dev.mj.instance"
const InstanceTag = "dev.mj.instance"

// ContainerWorkspace is the shared in-container workspace every container
// session used before per-session workspaces existed. New sessions record a
// path under it; see ContainerWorkspaceRoot.
const ContainerWorkspace = "/workspace"

// ProvisionStageKind names a ProvisionStage variant. The values are the Rust
// variant names, which serde writes for this externally tagged enum.
type ProvisionStageKind string

const (
	// ProvisionStagePullingImage waits for a background download of this
	// target's image to finish, rather than starting a second download of
	// the same image.
	ProvisionStagePullingImage ProvisionStageKind = "PullingImage"
	// ProvisionStageWaitingForImagePull is queued behind another task pulling
	// this image. This is waiting for a turn, not work, so it never counts as
	// a stall.
	ProvisionStageWaitingForImagePull        ProvisionStageKind = "WaitingForImagePull"
	ProvisionStageWaitingForContainerUpgrade ProvisionStageKind = "WaitingForContainerUpgrade"
	// ProvisionStageWaitingForWorkerStore is queued behind another task
	// holding the worker binary store for this target. This is waiting for a
	// turn, not work.
	ProvisionStageWaitingForWorkerStore ProvisionStageKind = "WaitingForWorkerStore"
	// ProvisionStageWaitingForSshConnection is queued behind another task
	// opening the shared SSH connection to this host. This is waiting for a
	// turn, not work.
	ProvisionStageWaitingForSshConnection ProvisionStageKind = "WaitingForSshConnection"
	// ProvisionStageWaitingForStartSlot is queued behind other children
	// starting in the same container. This is waiting for a turn, not work,
	// so it never counts as a stall.
	ProvisionStageWaitingForStartSlot ProvisionStageKind = "WaitingForStartSlot"
	ProvisionStageProvisioning        ProvisionStageKind = "Provisioning"
	ProvisionStageBooting             ProvisionStageKind = "Booting"
	ProvisionStageCloning             ProvisionStageKind = "Cloning"
	ProvisionStageSyncing             ProvisionStageKind = "Syncing"
	ProvisionStageRestoring           ProvisionStageKind = "Restoring"
	ProvisionStageStarting            ProvisionStageKind = "Starting"
	// ProvisionStageInstalling carries Harness.
	ProvisionStageInstalling ProvisionStageKind = "Installing"
	// ProvisionStagePreparingHarness carries Harness, Step and SinceMs.
	ProvisionStagePreparingHarness  ProvisionStageKind = "PreparingHarness"
	ProvisionStageCompacting        ProvisionStageKind = "Compacting"
	ProvisionStageRecoveryCopy      ProvisionStageKind = "RecoveryCopy"
	ProvisionStageVerifying         ProvisionStageKind = "Verifying"
	ProvisionStageClosing           ProvisionStageKind = "Closing"
	ProvisionStageStoppingTarget    ProvisionStageKind = "StoppingTarget"
	ProvisionStageRemovingContainer ProvisionStageKind = "RemovingContainer"
	ProvisionStageRemovingStorage   ProvisionStageKind = "RemovingStorage"
	ProvisionStageCleaningCache     ProvisionStageKind = "CleaningCache"
)

// provisionStageOrder is the Rust declaration order, which derive(Ord) uses.
var provisionStageOrder = []ProvisionStageKind{
	ProvisionStagePullingImage, ProvisionStageWaitingForImagePull,
	ProvisionStageWaitingForContainerUpgrade, ProvisionStageWaitingForWorkerStore,
	ProvisionStageWaitingForSshConnection, ProvisionStageWaitingForStartSlot,
	ProvisionStageProvisioning, ProvisionStageBooting, ProvisionStageCloning,
	ProvisionStageSyncing, ProvisionStageRestoring, ProvisionStageStarting,
	ProvisionStageInstalling, ProvisionStagePreparingHarness, ProvisionStageCompacting,
	ProvisionStageRecoveryCopy, ProvisionStageVerifying, ProvisionStageClosing,
	ProvisionStageStoppingTarget, ProvisionStageRemovingContainer,
	ProvisionStageRemovingStorage, ProvisionStageCleaningCache,
}

// ProvisionStage is the launch phase a command belongs to, reported as
// launch progress. One struct with a kind field: Harness is set for
// Installing and PreparingHarness, Step and SinceMs for PreparingHarness.
type ProvisionStage struct {
	Kind    ProvisionStageKind
	Harness HarnessKind
	Step    string
	SinceMs int64
}

// Compare orders stages as Rust's derived Ord does: by variant, then by
// the variant's fields.
func (s ProvisionStage) Compare(other ProvisionStage) int {
	rank := func(kind ProvisionStageKind) int {
		return slices.Index(provisionStageOrder, kind)
	}
	if c := cmp.Compare(rank(s.Kind), rank(other.Kind)); c != 0 {
		return c
	}
	switch s.Kind {
	case ProvisionStageInstalling:
		return cmp.Compare(HarnessKindOrdinal(s.Harness), HarnessKindOrdinal(other.Harness))
	case ProvisionStagePreparingHarness:
		if c := cmp.Compare(HarnessKindOrdinal(s.Harness), HarnessKindOrdinal(other.Harness)); c != 0 {
			return c
		}
		if c := cmp.Compare(s.Step, other.Step); c != 0 {
			return c
		}
		return cmp.Compare(s.SinceMs, other.SinceMs)
	default:
		return 0
	}
}

// MarshalJSON writes serde's externally tagged form: a unit variant as its
// name, Installing as {"Installing": harness} and PreparingHarness as
// {"PreparingHarness": {"harness", "step", "since_ms"}}.
func (s ProvisionStage) MarshalJSON() ([]byte, error) {
	switch s.Kind {
	case ProvisionStageInstalling:
		return json.Marshal(map[string]HarnessKind{string(s.Kind): s.Harness})
	case ProvisionStagePreparingHarness:
		return json.Marshal(map[string]any{string(s.Kind): struct {
			Harness HarnessKind `json:"harness"`
			Step    string      `json:"step"`
			SinceMs int64       `json:"since_ms"`
		}{s.Harness, s.Step, s.SinceMs}})
	default:
		return json.Marshal(string(s.Kind))
	}
}

// UnmarshalJSON reads serde's externally tagged form.
func (s *ProvisionStage) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		for _, kind := range provisionStageOrder {
			if string(kind) == name && kind != ProvisionStageInstalling && kind != ProvisionStagePreparingHarness {
				*s = ProvisionStage{Kind: kind}
				return nil
			}
		}
		return fmt.Errorf("unknown variant `%s` of ProvisionStage", name)
	}
	var tagged map[string]json.RawMessage
	if err := json.Unmarshal(data, &tagged); err != nil {
		return err
	}
	if len(tagged) != 1 {
		return errors.New("ProvisionStage must be a string or a single-key object")
	}
	for name, body := range tagged {
		switch ProvisionStageKind(name) {
		case ProvisionStageInstalling:
			var harness HarnessKind
			if err := json.Unmarshal(body, &harness); err != nil {
				return err
			}
			*s = ProvisionStage{Kind: ProvisionStageInstalling, Harness: harness}
		case ProvisionStagePreparingHarness:
			var fields struct {
				Harness HarnessKind `json:"harness"`
				Step    string      `json:"step"`
				SinceMs int64       `json:"since_ms"`
			}
			if err := json.Unmarshal(body, &fields); err != nil {
				return err
			}
			*s = ProvisionStage{Kind: ProvisionStagePreparingHarness, Harness: fields.Harness, Step: fields.Step, SinceMs: fields.SinceMs}
		default:
			return fmt.Errorf("unknown variant `%s` of ProvisionStage", name)
		}
	}
	return nil
}

// Label is the stage's name in launch progress, in English: the daemon logs
// it and sends it to the web viewer and the API.
func (s ProvisionStage) Label() string { return s.label(l10n.For(l10n.English)) }

// DisplayLabel is Label in the interface's language, for the terminal's
// launch progress.
func (s ProvisionStage) DisplayLabel() string { return s.label(l10n.Current()) }

func (s ProvisionStage) label(l l10n.Localizer) string {
	switch s.Kind {
	case ProvisionStagePullingImage:
		return l.T("Pull image")
	case ProvisionStageWaitingForImagePull:
		return l.T("Waiting for another image pull")
	case ProvisionStageWaitingForContainerUpgrade:
		return l.T("Container upgrade pending; waiting for accepted work")
	case ProvisionStageWaitingForWorkerStore:
		return l.T("Waiting for shared target content")
	case ProvisionStageWaitingForSshConnection:
		return l.T("Waiting for an SSH connection to open")
	case ProvisionStageWaitingForStartSlot:
		return l.T("Waiting for a start slot")
	case ProvisionStageProvisioning:
		return l.Tc("launch stage", "Provision")
	case ProvisionStageBooting:
		return l.Tc("launch stage", "Boot")
	case ProvisionStageCloning:
		return l.Tc("launch stage", "Clone")
	case ProvisionStageSyncing:
		return l.Tc("launch stage", "Sync")
	case ProvisionStageRestoring:
		return l.Tc("launch stage", "Restore")
	case ProvisionStageStarting:
		return l.Tc("launch stage", "Start")
	case ProvisionStageInstalling:
		return l.F("Installing %s", s.Harness.DisplayName())
	case ProvisionStagePreparingHarness:
		return l.F("Preparing %s: %s", s.Harness.DisplayName(), s.Step)
	case ProvisionStageCompacting:
		return l.Tc("launch stage", "Compact")
	case ProvisionStageRecoveryCopy:
		return l.T("Recovery copy")
	case ProvisionStageVerifying:
		return l.Tc("launch stage", "Verify")
	case ProvisionStageClosing:
		return l.T("Shut down agent")
	case ProvisionStageStoppingTarget:
		return l.T("Stop target")
	case ProvisionStageRemovingContainer:
		return l.T("Remove container")
	case ProvisionStageRemovingStorage:
		return l.T("Remove container storage")
	default:
		return l.T("Clean cache")
	}
}

// PausesStallClock reports whether time in this stage stays off a stall
// clock. Queue time is not progress: the stage waits for a turn behind other
// work, and admission ends it. Harness preparation reports its own progress
// and failure (the native startup deadline is likewise suspended during it),
// and one step, such as a download, can be slow without being stuck.
func (s ProvisionStage) PausesStallClock() bool {
	switch s.Kind {
	case ProvisionStageWaitingForImagePull, ProvisionStageWaitingForContainerUpgrade,
		ProvisionStageWaitingForWorkerStore, ProvisionStageWaitingForSshConnection,
		ProvisionStageWaitingForStartSlot, ProvisionStagePreparingHarness:
		return true
	default:
		return false
	}
}

// StartedAtEpochSeconds: the worker owns the start time for harness
// preparation. Other stages start when the controller observes them.
func (s ProvisionStage) StartedAtEpochSeconds() (uint64, bool) {
	if s.Kind != ProvisionStagePreparingHarness {
		return 0, false
	}
	return uint64(max(s.SinceMs, 0) / 1_000), true
}

// SensitiveCommandInput is input that must reach the child without becoming
// part of its arguments, environment, serialized plan, or debug
// representation.
type SensitiveCommandInput struct {
	bytes []byte
}

// String redacts the input.
func (SensitiveCommandInput) String() string { return "<redacted>" } //l10n:ignore debug form for logs and test failures

// StreamReplyObserver receives a streamed command's stdout replies, after SSH
// framing has been removed. A nil chunk is the Rust None: end of an accepted
// stream, so input awaiting a reply can finish even when the remote command
// exits early. Non-empty chunks only are reported otherwise. Cancellation
// reports nil at once, before stdin closes, and output that was already on
// its way can follow it.
type StreamReplyObserver func(chunk []byte)

// StreamReply wraps a StreamReplyObserver; two are equal only when they are
// the same observer.
type StreamReply struct {
	observer StreamReplyObserver
}

// CommandObserver receives the executor's activity during one streamed
// command.
type CommandObserver struct {
	report func(CommandActivity)
}

func (o *CommandObserver) reportActivity(activity CommandActivity) {
	o.report(activity)
}

// CommandActivityKind names a CommandActivity variant.
type CommandActivityKind int

const (
	CommandActivityStdinStarted CommandActivityKind = iota
	// CommandActivityStdinBytes carries Bytes.
	CommandActivityStdinBytes
	CommandActivityStdinFinished
	// CommandActivityStageStarted carries Stage.
	CommandActivityStageStarted
	// CommandActivityStageFinished carries Stage.
	CommandActivityStageFinished
)

// CommandActivity is one event from the process executor during one
// streamed command.
type CommandActivity struct {
	Kind  CommandActivityKind
	Bytes int
	Stage ProvisionStage
}

// CommandSpec is one argv command of an execution plan.
type CommandSpec struct {
	Program string
	// arg0 overrides `argv[0]` when the child's login mode is encoded there
	// rather than in an argument. This is executor-local (Unix only) and is
	// not serialized.
	arg0 *string
	Args []string
	Env  map[string]string
	// EnvRemove lists ambient variables to remove before the child starts.
	// Used for a probe that must not see the daemon's inherited credentials.
	EnvRemove []string
	// ClearEnv replaces ambient process variables with the explicitly
	// supplied environment.
	ClearEnv bool
	// SensitiveOutput: output carries credentials and must not be inspected
	// by diagnostic observers. A full disk it reports is still recorded, with
	// none of its words. Executor-local, never persisted in command plans.
	SensitiveOutput bool
	// WarnOnStderr logs non-empty stderr at WARN even when the command exits
	// 0. Executor-local, never persisted in command plans.
	WarnOnStderr bool
	// windows says which operating system's command line this is (see
	// WindowsCommand). Executor-local, never persisted in command plans.
	windows WindowsCommand
	// windowsStoragePaths are the inputs to the second SSH command, resolved
	// against the login reported by the first. They never enter argv.
	windowsStoragePaths []string
	// windowsHost is what a Windows controller runs in place of this command's
	// script when it drives its own computer (see OnThisHost); an SSH host
	// runs the command line. Executor-local, never persisted in command plans.
	windowsHost []HostStep
	Cwd         *string
	Purpose     string
	Stage       *ProvisionStage
	// ParallelGroup: commands that share this marker and appear
	// consecutively in a plan's command list may run concurrently under
	// CommandPlan.ExecuteConcurrent. Commands without a marker, or whose
	// neighbors do not share it, keep running strictly in plan order.
	ParallelGroup *uint32
	// CreatesTarget: this command brings the session's target into
	// existence. Every command after it in a provisioning plan runs against
	// a target that already exists, so a later failure owes that target's
	// teardown.
	CreatesTarget bool
	// Detaches: this command deliberately leaves a process running after it
	// exits: it starts a detached worker, or backgrounds a connection master
	// that reads and writes through a helper in the command's own group,
	// whose lifetime belongs to the session rather than to the launch. The
	// executor still gives the command its own process group, and
	// cancellation still signals that group. The group outlives the command
	// only when the command exits successfully: after a failed exit (a
	// non-zero status or a signal) the executor ends the group as for any
	// other command.
	Detaches bool
	// preserveChildrenOnCancel lets child processes finish if the supervisor
	// cancels this command. The caller must ensure children can complete
	// without the command process. Executor-local; not serialized.
	preserveChildrenOnCancel bool
	// untilOwnerExits ends the command and its process group with this
	// process, however this process ends (see CaptureUntilOwnerExits).
	// Executor-local; not serialized.
	untilOwnerExits bool
	// shutdownOnly: run for the supervisor's daemon shutdown only: a
	// person's cancellation and the operation deadline do not stop it (see
	// ShutdownOnly). Executor-local behavior, not part of serialized plans.
	shutdownOnly bool
	// identityProbe marks the network fallback for project identity.
	// Executor-local, never serialized.
	identityProbe bool
	// withoutTerminal starts the command in a session of its own, which has
	// no controlling terminal, instead of only a process group of its own
	// (see WithoutControllingTerminal). Executor-local, not serialized.
	withoutTerminal bool
	// SSHDestination is the SSH destination this command opens a connection
	// to, when it does. Tagged commands retry a server refusal before
	// authentication rather than reporting it as a command failure.
	SSHDestination *string
	// storageConnection is the SSH connection (StorageConnectionOf) this
	// command's storage failures are charged to: set by WithStorageOwner, or
	// captured when the SSH session is leased, because the executors clear
	// SSHSession before the command finishes (see StorageConnection).
	// Executor-local, never persisted in command plans.
	storageConnection string
	// writesLocally: this command's own writes land on this machine although
	// it connects to SSHDestination (SCPDownload), so a full disk it reports
	// is this machine's. Executor-local, never persisted in command plans.
	writesLocally bool
	// writesPath is the one target path this command writes, for a command
	// whose full-disk error does not name it, such as `cat > path`; empty
	// means unknown. Executor-local, never persisted in command plans.
	writesPath string
	// errorPaths says whose paths this command's errors name. Executor-local,
	// never persisted in command plans.
	errorPaths errorPaths
	// stderrPeer is the SSH destination of the second host this command
	// drives, whose error lines TagPeerStderr marked; empty means none.
	// stderrPeerConnection is that host's connection (StorageConnectionOf).
	// Executor-local, never persisted in command plans.
	stderrPeer           string
	stderrPeerConnection string
	// peerErrorPaths is errorPaths for the second host's errors.
	peerErrorPaths errorPaths
	// SSHSession is the shared SSH connection this command runs on as one
	// session, when it does. Just before spawning, the executor leases a
	// session on one of the connection's masters with SshSessionsLease and
	// puts the options that bind the command to that master in front of its
	// arguments (see CommandSpec.OpenSSHSession). The arguments stored here
	// never contain them.
	SSHSession *SshSessionRequest
	// SSHSessionProbe: the session is a fail-fast probe: it is counted on a
	// shard but never opens a master (see CommandSpec.SSHProbeSession).
	SSHSessionProbe bool
	// unsharedSSH leaves the caller's SSH arguments unchanged while retaining the host guard.
	unsharedSSH bool
	// sshLocalCommand is an explicitly local invocation, not a target command.
	sshLocalCommand bool
	// SSHGzipStdin and SSHGzipStdout compress stdin or stdout on the SSH
	// wire (GzipSSHStdin, GzipSSHStdout). Always serialized, as serde writes
	// them without a skip condition.
	SSHGzipStdin  bool
	SSHGzipStdout bool
	// sshStartMarker: the remote command line starts by printing
	// SSHStartMarker, so the reader of this command's stdout strips it and
	// the command's start is known from it. Set only by OpenSSHSession, on
	// the command it returns.
	sshStartMarker bool
	// sensitiveStdin is input that must reach the child without becoming
	// part of its arguments, environment, serialized plan, or debug
	// representation.
	sensitiveStdin *SensitiveCommandInput
	// sensitiveEnv is environment that must reach the child without becoming
	// part of its arguments, serialized plan or debug representation. It
	// joins Env just before the child starts (see OnThisHost).
	sensitiveEnv map[string]*SensitiveCommandInput
	// KeepStdinOpen keeps the stdin pipe open after sending the initial
	// input. On cancellation it is closed first so a cooperating command can
	// clean up before being killed.
	KeepStdinOpen bool
	// transportRetry: this command may run again after its transport failed.
	// transportReset runs before each retry to discard a partial attempt.
	// Executor-local, never persisted in command plans.
	transportRetry bool
	transportReset []CommandSpec
	streamReply    *StreamReply
	observer       *CommandObserver
}

// commandSpecWire is CommandSpec's serialized shape, in serde field order.
type commandSpecWire struct {
	Program         string             `json:"program"`
	Args            []string           `json:"args"`
	Env             map[string]string  `json:"env"`
	EnvRemove       []string           `json:"env_remove,omitempty"`
	ClearEnv        bool               `json:"clear_env,omitempty"`
	Cwd             *string            `json:"cwd,omitempty"`
	Purpose         string             `json:"purpose"`
	Stage           *ProvisionStage    `json:"stage"`
	ParallelGroup   *uint32            `json:"parallel_group"`
	CreatesTarget   bool               `json:"creates_target,omitempty"`
	Detaches        bool               `json:"detaches,omitempty"`
	SSHDestination  *string            `json:"ssh_destination,omitempty"`
	SSHSession      *SshSessionRequest `json:"ssh_session,omitempty"`
	SSHSessionProbe bool               `json:"ssh_session_probe,omitempty"`
	SSHGzipStdin    bool               `json:"ssh_gzip_stdin"`
	SSHGzipStdout   bool               `json:"ssh_gzip_stdout"`
	SSHStartMarker  bool               `json:"ssh_start_marker,omitempty"`
	KeepStdinOpen   bool               `json:"keep_stdin_open,omitempty"`
}

// Equal is CommandSpec's derived PartialEq: every field equal, the stream
// reply and the observer only when they are the same one.
func (c CommandSpec) Equal(other CommandSpec) bool {
	// A copied spec shares both pointers, as a cloned Rust spec shares the
	// Arc that Arc::ptr_eq compares.
	if c.observer != other.observer || c.streamReply != other.streamReply {
		return false
	}
	c.observer, other.observer = nil, nil
	c.streamReply, other.streamReply = nil, nil
	return ValueEqual(c, other)
}

// MarshalJSON writes the persisted fields only, as serde does.
func (c CommandSpec) MarshalJSON() ([]byte, error) {
	wire := commandSpecWire{
		Program: c.Program, Args: c.Args, Env: c.Env, EnvRemove: c.EnvRemove,
		ClearEnv: c.ClearEnv, Cwd: c.Cwd, Purpose: c.Purpose, Stage: c.Stage,
		ParallelGroup: c.ParallelGroup, CreatesTarget: c.CreatesTarget,
		Detaches: c.Detaches, SSHDestination: c.SSHDestination,
		SSHSession: c.SSHSession, SSHSessionProbe: c.SSHSessionProbe,
		SSHGzipStdin: c.SSHGzipStdin, SSHGzipStdout: c.SSHGzipStdout,
		SSHStartMarker: c.sshStartMarker, KeepStdinOpen: c.KeepStdinOpen,
	}
	if wire.Args == nil {
		wire.Args = []string{}
	}
	if wire.Env == nil {
		wire.Env = map[string]string{}
	}
	return json.Marshal(wire)
}

// UnmarshalJSON reads the persisted fields; executor-local fields stay zero.
func (c *CommandSpec) UnmarshalJSON(data []byte) error {
	var wire commandSpecWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*c = CommandSpec{
		Program: wire.Program, Args: wire.Args, Env: wire.Env, EnvRemove: wire.EnvRemove,
		ClearEnv: wire.ClearEnv, Cwd: wire.Cwd, Purpose: wire.Purpose, Stage: wire.Stage,
		ParallelGroup: wire.ParallelGroup, CreatesTarget: wire.CreatesTarget,
		Detaches: wire.Detaches, SSHDestination: wire.SSHDestination,
		SSHSession: wire.SSHSession, SSHSessionProbe: wire.SSHSessionProbe,
		SSHGzipStdin: wire.SSHGzipStdin, SSHGzipStdout: wire.SSHGzipStdout,
		sshStartMarker: wire.SSHStartMarker, KeepStdinOpen: wire.KeepStdinOpen,
	}
	if c.Env == nil {
		c.Env = map[string]string{}
	}
	return nil
}

// NewCommandSpec builds a command running program with args.
func NewCommandSpec(program string, args []string) CommandSpec {
	return CommandSpec{
		Program: program,
		Args:    append([]string{}, args...),
		Env:     map[string]string{},
	}
}

// Observe streamed stdin and any stages reported while opening SSH.
// Callbacks may run on the writer goroutine and are local to this execution.
func (c CommandSpec) Observe(report func(CommandActivity)) CommandSpec {
	c.observer = &CommandObserver{report: report}
	return c
}

// Arg0 starts the program with a specific `argv[0]` (Unix only).
//
// POSIX shells use `-l`, but C shells recognize login mode from a leading
// dash in `argv[0]` (for example, `-tcsh`). SSH does the same when it
// starts an account's login shell.
func (c CommandSpec) Arg0(arg0 string) CommandSpec {
	c.arg0 = &arg0
	return c
}

// WithStreamReply reports the command's stdout replies to observer.
func (c CommandSpec) WithStreamReply(observer StreamReplyObserver) CommandSpec {
	c.streamReply = &StreamReply{observer: observer}
	return c
}

// WithPurpose sets the purpose (Rust: CommandSpec::purpose).
func (c CommandSpec) WithPurpose(purpose string) CommandSpec {
	c.Purpose = purpose
	return c
}

// WithStage sets the stage (Rust: CommandSpec::stage).
func (c CommandSpec) WithStage(stage ProvisionStage) CommandSpec {
	c.Stage = &stage
	return c
}

// WithParallelGroup marks this command as eligible to run concurrently with
// its plan-adjacent siblings that share the same group (Rust:
// CommandSpec::parallel_group).
func (c CommandSpec) WithParallelGroup(group uint32) CommandSpec {
	c.ParallelGroup = &group
	return c
}

// WithWarnOnStderr logs non-empty stderr at WARN when this command succeeds
// (Rust: CommandSpec::warn_on_stderr).
func (c CommandSpec) WithWarnOnStderr() CommandSpec {
	c.WarnOnStderr = true
	return c
}

// WithTransportRetry marks this command safe to run again after its transport
// failed. reset commands run before each retry to discard a partial attempt;
// they must themselves be safe to repeat.
func (c CommandSpec) WithTransportRetry(reset ...CommandSpec) CommandSpec {
	c.transportRetry = true
	c.transportReset = slices.Clone(reset)
	return c
}

// TransportRetry reports whether a failed run may be retried after a
// transport failure and the commands that reset a partial attempt.
func (c *CommandSpec) TransportRetry() ([]CommandSpec, bool) {
	if !c.transportRetry {
		return nil, false
	}
	return slices.Clone(c.transportReset), true
}

// WithSSHDestination records that this command opens an `ssh` connection to
// destination, which is the host (or `user@host`) argument, never an option
// value (Rust: CommandSpec::ssh_destination).
func (c CommandSpec) WithSSHDestination(destination string) CommandSpec {
	c.SSHDestination = &destination
	return c
}

// WithSSHSession records that this command is an `ssh` or `scp` invocation
// that runs as one session on ssh's shared connection. It also opens a
// connection to that destination when sharing is off, so a server's refusal
// of it is retried the same way (Rust: CommandSpec::ssh_session).
func (c CommandSpec) WithSSHSession(ssh *SshTarget, class SshTrafficClass) CommandSpec {
	destination := ssh.Destination
	c.SSHDestination = &destination
	c.SSHSession = &SshSessionRequest{Target: ssh.Clone(), Class: class}
	return c
}

// WithLocalSSHCommand marks a local invocation that does not address a target host.
func (c CommandSpec) WithLocalSSHCommand() CommandSpec {
	c.sshLocalCommand = true
	return c
}

// WithUnsharedSSHHost records the target for the host guard without leasing a connection.
func (c CommandSpec) WithUnsharedSSHHost(ssh *SshTarget) CommandSpec {
	destination := c.SSHDestination
	c = c.WithSSHSession(ssh, SshTrafficClassControl)
	c.SSHDestination = destination
	c.unsharedSSH = true
	return c
}

// GzipSSHStdin compresses stdin on the SSH wire using gzip, after remote
// admission. If input fails, the command fails, but the remote consumer may
// see EOF first. It must check input completeness before committing changes.
func (c CommandSpec) GzipSSHStdin() CommandSpec {
	c.SSHGzipStdin = true
	return c
}

// GzipSSHStdout compresses remote stdout on the SSH wire using gzip.
func (c CommandSpec) GzipSSHStdout() CommandSpec {
	c.SSHGzipStdout = true
	return c
}

// SSHBulkVariant is this Control-lane `ssh` command moved to the Bulk lane,
// keeping its proxy command; false for a command on no session or already
// off the Control lane. The variant is a deep copy, as Rust's clone is.
func (c CommandSpec) SSHBulkVariant() (CommandSpec, bool) {
	request := c.SSHSession
	if request == nil || request.Class != SshTrafficClassControl {
		return CommandSpec{}, false
	}
	variant := c.Clone()
	variant.SSHSession = &SshSessionRequest{Target: request.Target.Clone(), Class: SshTrafficClassBulk}
	return variant, true
}

// Clone is Rust's derived Clone: owned fields are copied, so changing the
// copy's arguments, environment or optional fields leaves c alone. The
// sensitive input, stream reply and observer are shared, as Rust's Arcs are.
func (c CommandSpec) Clone() CommandSpec {
	clonePointer := func(value *string) *string {
		if value == nil {
			return nil
		}
		copied := *value
		return &copied
	}
	c.arg0 = clonePointer(c.arg0)
	c.Args = slices.Clone(c.Args)
	c.Env = maps.Clone(c.Env)
	c.EnvRemove = slices.Clone(c.EnvRemove)
	c.windowsHost = slices.Clone(c.windowsHost)
	c.sensitiveEnv = maps.Clone(c.sensitiveEnv)
	c.Cwd = clonePointer(c.Cwd)
	if c.Stage != nil {
		stage := *c.Stage
		c.Stage = &stage
	}
	if c.ParallelGroup != nil {
		group := *c.ParallelGroup
		c.ParallelGroup = &group
	}
	c.transportReset = slices.Clone(c.transportReset)
	c.SSHDestination = clonePointer(c.SSHDestination)
	if c.SSHSession != nil {
		c.SSHSession = &SshSessionRequest{Target: c.SSHSession.Target.Clone(), Class: c.SSHSession.Class}
	}
	return c
}

// SSHProbeSession records that this command is a fail-fast `ssh` probe, such
// as a target validation, that joins ssh's shared connection without ever
// opening a master. Its short timeouts and keepalives belong to the probe
// alone: a master opened by it would impose them on every later session. The
// probe still uses one of the master's sessions while it runs, so the
// executor counts it in the session ledger like any other session.
func (c CommandSpec) SSHProbeSession(ssh *SshTarget) CommandSpec {
	c = c.WithSSHSession(ssh, SshTrafficClassControl)
	c.SSHSessionProbe = true
	return c
}

// OpenSSHSession leases the SSH session this command asks for and returns the
// command as it must be spawned, with the lease that must outlive the child.
//
// An `ssh` command's remote line is prefixed to print SSHStartMarker first.
// The reader of its stdout must strip it and report the start to the lease's
// StartGate (see SessionCommand.Gate); the executors and
// `spawn_session_proxy` do. A command without a session request is returned
// unchanged. executor runs the master check and, when needed, the opener.
// walk is the command's walk across the connection's shards: a command that
// retries after a refusal passes the same walk to each attempt (see
// SshRefusalRetry.Walk).
func (c *CommandSpec) OpenSSHSession(executor CommandExecutor, walk *SshWalk) (*SessionCommand, error) {
	return c.leaseSSHSession(executor, walk, true)
}

// OpenSSHSessionWithoutMarker is OpenSSHSession for a command whose `ssh` is
// run by another program that reads its stdout as its own protocol, such as
// the shell wrapper Move gives `rsync --rsh`: no marker is added, and nothing
// reports the session's start, so it counts only as a reservation.
func (c *CommandSpec) OpenSSHSessionWithoutMarker(executor CommandExecutor, walk *SshWalk) (*SessionCommand, error) {
	return c.leaseSSHSession(executor, walk, false)
}

func (c *CommandSpec) leaseSSHSession(executor CommandExecutor, walk *SshWalk, marker bool) (*SessionCommand, error) {
	if c.SSHSession == nil {
		program := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.ReplaceAll(c.Program, `\`, "/"))), ".exe")
		if (program == "ssh" || program == "scp") && !c.sshLocalCommand {
			return nil, fmt.Errorf("SSH target is required for %s", c.Purpose)
		}
		if c.SSHGzipStdin || c.SSHGzipStdout {
			raw := c.Clone()
			raw.SSHGzipStdin = false
			raw.SSHGzipStdout = false
			return &SessionCommand{command: &raw}, nil
		}
		return &SessionCommand{command: c}, nil
	}
	ssh := &c.SSHSession.Target
	// Before the lease, the spawn, and any read of a caller's stream.
	if err := c.RefuseUnsupportedHost(ssh.Os); err != nil {
		return nil, err
	}
	if c.unsharedSSH {
		command := c.Clone()
		command.releaseSSHSession()
		command.unsharedSSH = false
		return &SessionCommand{command: &command}, nil
	}
	waiting := BlockingOperationStart(
		fmt.Sprintf("lease SSH connection to %s for %s", ssh.Destination, c.Purpose),
		"ssh",
	)
	defer waiting.End()
	var lease *SshSessionLease
	if c.SSHSessionProbe {
		lease = SshSessionsLeaseProbe(ssh, walk)
	} else {
		reporting := &SshStageReporter{executor: executor, observer: c.observer}
		var err error
		lease, err = SshSessionsLease(ssh, c.SSHSession.Class, reporting, walk)
		if err != nil {
			return nil, err
		}
	}
	command := *c
	command.releaseSSHSession()
	command.SSHSessionProbe = false
	command.Args = SessionCommandArgs(c.Program, c.Args, ssh, lease)
	if c.KeepStdinOpen && c.Program == "ssh" {
		configureStdinLifetime(&command.Args)
	}
	// A Windows command line is not POSIX shell text: it takes no `sh -c`
	// gzip wrapper. Its start marker is printed the Windows way (see
	// windowsLineWithStartMarker).
	windows := c.IsWindowsCommand()
	if windows {
		if c.SSHGzipStdin || c.SSHGzipStdout {
			return nil, fmt.Errorf("SSH gzip is not supported on Windows targets: %s", c.Purpose)
		}
	} else if c.Program != "ssh" {
		command.SSHGzipStdin = false
		command.SSHGzipStdout = false
	} else if len(command.Args) > 0 {
		last := len(command.Args) - 1
		command.Args[last] = gzipSSHLine(command.Args[last], command.SSHGzipStdin, command.SSHGzipStdout)
	}
	// The remote command line is the last argument of every `ssh` session
	// the builders in targets_ssh.go make; `scp` has none.
	if marker && c.Program == "ssh" && len(command.Args) > 0 {
		last := len(command.Args) - 1
		if windows {
			line, err := c.windowsLineWithStartMarker(command.Args[last])
			if err != nil {
				return nil, err
			}
			command.Args[last] = line
		} else {
			command.Args[last] = withStartMarker(command.Args[last])
		}
		command.sshStartMarker = true
	}
	return &SessionCommand{command: &command, lease: lease}, nil
}

// WithKeepStdinOpen retains the stdin pipe as a lifetime signal after any
// initial input (Rust: CommandSpec::keep_stdin_open).
func (c CommandSpec) WithKeepStdinOpen() CommandSpec {
	c.KeepStdinOpen = true
	return c
}

// ExpectsSSHStartMarker reports whether the command's stdout starts with
// SSHStartMarker.
func (c *CommandSpec) ExpectsSSHStartMarker() bool {
	return c.sshStartMarker
}

// WithCreatesTarget marks this command as the one that creates the session's
// target (Rust: CommandSpec::creates_target).
func (c CommandSpec) WithCreatesTarget() CommandSpec {
	c.CreatesTarget = true
	return c
}

// PreserveChildrenOnCancel keeps child processes running if the supervising
// executor stops waiting.
func (c CommandSpec) PreserveChildrenOnCancel() CommandSpec {
	c.preserveChildrenOnCancel = true
	return c
}

// UntilOwnerExits stops this command when this process ends, even by a crash.
// It is for a command that only reads: one that changes a login must finish.
func (c CommandSpec) UntilOwnerExits() CommandSpec {
	c.untilOwnerExits = true
	return c
}

// WithoutControllingTerminal starts the command with no controlling
// terminal, so nothing it starts can open /dev/tty to ask a question. A
// process group of its own is not enough when this process has a terminal:
// a background group that reads the terminal is stopped, not refused, and
// waits for an answer no one sees. The command still leads its own process
// group, which cancellation signals. Nothing changes on Windows.
func (c CommandSpec) WithoutControllingTerminal() CommandSpec {
	c.withoutTerminal = true
	return c
}

// ShutdownOnly stops this command only for daemon shutdown. Prefer
// NewShutdownOnly; this is for code that rewrites a command it received
// from one.
func (c CommandSpec) ShutdownOnly() CommandSpec {
	c.shutdownOnly = true
	return c
}

// IsShutdownOnly reports whether only daemon shutdown may stop this command.
func (c *CommandSpec) IsShutdownOnly() bool {
	return c.shutdownOnly
}

// WithSensitiveStdin feeds private file content through the shared
// concurrent pipe handler. The bytes stay out of argv, environments,
// serialization, and debug output.
func (c CommandSpec) WithSensitiveStdin(input []byte) CommandSpec {
	c.sensitiveStdin = &SensitiveCommandInput{bytes: input}
	return c
}

// StreamReplyObserver is the observer WithStreamReply set, nil without one,
// for executors and test fakes.
func (c *CommandSpec) StreamReplyObserver() StreamReplyObserver {
	if c.streamReply == nil {
		return nil
	}
	return c.streamReply.observer
}

// SensitiveStdin is the command-owned input, for executors and test fakes.
func (c *CommandSpec) SensitiveStdin() ([]byte, bool) {
	if c.sensitiveStdin == nil {
		return nil, false
	}
	return c.sensitiveStdin.bytes, true
}

// WithSensitiveEnv gives the child name=value without it appearing in argv,
// serialization or debug output.
func (c CommandSpec) WithSensitiveEnv(name string, value []byte) CommandSpec {
	env := maps.Clone(c.sensitiveEnv)
	if env == nil {
		env = map[string]*SensitiveCommandInput{}
	}
	env[name] = &SensitiveCommandInput{bytes: value}
	c.sensitiveEnv = env
	return c
}

// SensitiveEnv is a command-owned secret variable, for test fakes.
func (c *CommandSpec) SensitiveEnv(name string) (string, bool) {
	value, ok := c.sensitiveEnv[name]
	if !ok {
		return "", false
	}
	return string(value.bytes), true
}

// SessionCommand is a command ready to spawn, together with the SSH session
// lease it runs on. Keep this value alive until the child has exited:
// releasing the lease frees the session slot.
type SessionCommand struct {
	command *CommandSpec
	lease   *SshSessionLease
}

// Command is the command to spawn.
func (s *SessionCommand) Command() *CommandSpec { return s.command }

// Lease is the session lease, when the command runs on a shared connection.
func (s *SessionCommand) Lease() *SshSessionLease { return s.lease }

// Gate is where the session stands, when its command prints the start
// marker: the reader of its stdout reports into it.
func (s *SessionCommand) Gate() *StartGate {
	if !s.command.sshStartMarker || s.lease == nil {
		return nil
	}
	return s.lease.Gate()
}

// IntoParts returns the command and its lease.
func (s *SessionCommand) IntoParts() (CommandSpec, *SshSessionLease) {
	return *s.command, s.lease
}

// CommandOutput is a finished command's exit status and output.
type CommandOutput struct {
	Status int
	Stdout []byte
	Stderr []byte
}

// DeploymentCapacityKind names the kind of a capacity probe target.
type DeploymentCapacityKind string

const (
	DeploymentCapacityKindHost     DeploymentCapacityKind = "host"
	DeploymentCapacityKindAwsFleet DeploymentCapacityKind = "aws_fleet"
)

// HostCapacityConnection is one SSH connection of a HostCapacityIdentity:
// the target and the template storage paths it measures.
type HostCapacityConnection struct {
	SSH   SshTarget
	Paths []string
}

func (c HostCapacityConnection) equal(other HostCapacityConnection) bool {
	return c.sameSource(other) && slices.Equal(c.Paths, other.Paths)
}

func (c HostCapacityConnection) sameSource(other HostCapacityConnection) bool {
	return SameStorageTarget(c.SSH, other.SSH)
}

// HostCapacityIdentity is the stable host probe inputs excluding live
// per-session storage paths. The poller uses this identity for immediate
// probes and in-flight validity, while executing every live path on
// periodic, manual and disk-full samples.
type HostCapacityIdentity struct {
	Connections []HostCapacityConnection
	// NitroTargetIDs are the sorted targets running Nitro sandboxes.
	// A route with any of them measures the pool and physical memory.
	NitroTargetIDs []string
	// NitroPool says the configured targets can use the pool as their
	// only budget. A regular container still charged to this machine
	// requires a physical memory budget too, even if its route moved.
	NitroPool bool
	// StorageConnections are the connections (StorageConnectionOf) the host's
	// storage probes measure through, configured ones then those only a live
	// session uses. A reading of the host's storage describes the same
	// connections or none.
	StorageConnections []string
	LocalTemplatePaths []string
}

// Equal reports whether both identities hold the same connections, storage
// connections and paths. The storage connections are part of the schedule's
// identity so that a round measuring one set of them cannot report after
// another connection joined and prune what that connection measured.
func (i HostCapacityIdentity) Equal(other HostCapacityIdentity) bool {
	return slices.EqualFunc(i.Connections, other.Connections, HostCapacityConnection.equal) &&
		slices.Equal(i.NitroTargetIDs, other.NitroTargetIDs) &&
		i.NitroPool == other.NitroPool &&
		slices.Equal(i.StorageConnections, other.StorageConnections) &&
		slices.Equal(i.LocalTemplatePaths, other.LocalTemplatePaths)
}

// SamplesNitroPool is whether the host's probes read the Nitro sandbox pool.
func (i *HostCapacityIdentity) SamplesNitroPool() bool {
	return i != nil && len(i.NitroTargetIDs) > 0
}

// SameSource reports whether a reading taken for one identity describes the
// other: the same connections, running the same probe. Storage paths do not
// count, because CPU and memory do not depend on them, and neither do which
// targets run Nitro sandboxes or whether the pool is the only budget, which
// decide how a reading is charged, not what it measures. nil is a host or
// fleet reached without SSH.
func (i *HostCapacityIdentity) SameSource(other *HostCapacityIdentity) bool {
	source := func(identity *HostCapacityIdentity) HostCapacityIdentity {
		if identity == nil {
			return HostCapacityIdentity{}
		}
		return *identity
	}
	a, b := source(i), source(other)
	return i.SamplesNitroPool() == other.SamplesNitroPool() && slices.EqualFunc(a.Connections, b.Connections, HostCapacityConnection.sameSource)
}

// DeploymentCapacityTarget is one host or AWS fleet whose capacity is
// probed.
type DeploymentCapacityTarget struct {
	StableIdentity *HostCapacityIdentity
	ID             string
	Host           string
	TargetIDs      []string
	Kind           DeploymentCapacityKind
	Local          bool
	// Probes holds one command per SSH connection or live AWS instance.
	// The daemon schedules each SSH connection separately. The local host
	// uses its own statistics and LocalStoragePaths.
	Probes []CommandSpec
	// StorageProbes measure free space per SSH connection or fleet instance,
	// separately from CPU and memory so a stalled mount costs only storage.
	StorageProbes []CommandSpec
	// FleetWorkspaces names one workspace per instance in the full probe
	// order. A round that skips any storage probe cannot report fleet disk.
	FleetWorkspaces []string
	// LocalStoragePaths are the paths on this machine whose filesystems
	// local targets write to. Empty for every other host, whose storage
	// probes carry their own paths.
	LocalStoragePaths []string
	StorageWarning    *string
	// ProbeError prevents a partial AWS fleet sample when one live instance
	// cannot be probed yet.
	ProbeError *string
}

// SameScheduleIdentity reports whether two targets would be probed on the
// same schedule: when both carry a stable identity, live per-session storage
// paths and probe commands do not count; otherwise the whole targets must be
// equal.
func (t *DeploymentCapacityTarget) SameScheduleIdentity(other *DeploymentCapacityTarget) bool {
	if t.StableIdentity != nil && other.StableIdentity != nil {
		return t.ID == other.ID &&
			t.Host == other.Host &&
			slices.Equal(t.TargetIDs, other.TargetIDs) &&
			t.Kind == other.Kind &&
			t.Local == other.Local &&
			configOptionalEqual(t.StorageWarning, other.StorageWarning) &&
			configOptionalEqual(t.ProbeError, other.ProbeError) &&
			t.StableIdentity.Equal(*other.StableIdentity)
	}
	// Rust's derived PartialEq over the whole target. reflect.DeepEqual also
	// tells a nil slice from an empty one, which Rust's Vec cannot hold; the
	// controller builds both sides the same way, so it only matters for
	// hand-built values.
	return reflect.DeepEqual(t, other)
}

type HostMemoryUsage struct {
	UsedBytes  uint64 `json:"used_bytes"`
	TotalBytes uint64 `json:"total_bytes"`
}

func (u *HostMemoryUsage) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "used_bytes", "total_bytes"); err != nil {
		return err
	}
	type plain HostMemoryUsage
	return json.Unmarshal(data, (*plain)(u))
}

// DeploymentCapacityUsage is one capacity reading.
type DeploymentCapacityUsage struct {
	// MachineFingerprint groups SSH connections to the same host when known.
	MachineFingerprint string  `json:"-"`
	EC2InstanceType    *string `json:"ec2_instance_type,omitempty"`
	// PhysicalMemory is physical RAM when the measured allocation budget is
	// a separate pool.
	PhysicalMemory *HostMemoryUsage `json:"physical_memory,omitempty"`
	// MemoryPool reports whether MemoryTotalBytes is a pool set aside for
	// sessions at boot (a Nitro host's sandbox memory) rather than the
	// host's RAM. A pool is already net of the host's own needs, so
	// admission applies no reserve to it. On a host that also runs other
	// containers, PhysicalMemory is their budget (HostCapacityIdentity's
	// NitroPool).
	MemoryPool       bool    `json:"memory_pool"`
	CPUPercent       *uint8  `json:"cpu_percent"`
	MemoryUsedBytes  uint64  `json:"memory_used_bytes"`
	MemoryTotalBytes uint64  `json:"memory_total_bytes"`
	LogicalCores     uint64  `json:"logical_cores"`
	DiskTotalBytes   *uint64 `json:"disk_total_bytes"`
	// Storage is free space on the filesystems Mjolnir writes to, per machine
	// probed: one for a host, one per connection that answered for an SSH
	// host several reach (HostStorageSample.Source), one per instance for a
	// fleet.
	Storage []HostStorageSample `json:"storage"`
}

// MarshalJSON writes Storage as [] when empty, as serde writes a Vec.
func (u DeploymentCapacityUsage) MarshalJSON() ([]byte, error) {
	type plain DeploymentCapacityUsage
	if u.Storage == nil {
		u.Storage = []HostStorageSample{}
	}
	return json.Marshal(plain(u))
}

func (u *DeploymentCapacityUsage) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "memory_pool", "memory_used_bytes", "memory_total_bytes", "logical_cores", "storage"); err != nil {
		return err
	}
	type plain DeploymentCapacityUsage
	return json.Unmarshal(data, (*plain)(u))
}

// HostMemory is the host's physical memory reading: PhysicalMemory when the
// measured budget is a separate pool, else the measured memory itself.
func (u *DeploymentCapacityUsage) HostMemory() HostMemoryUsage {
	if u.PhysicalMemory != nil {
		return *u.PhysicalMemory
	}
	return HostMemoryUsage{UsedBytes: u.MemoryUsedBytes, TotalBytes: u.MemoryTotalBytes}
}

// AdditionalMount is an additional directory made available to one session.
//
// Containers use isolated mounts. Remote targets may instead receive a
// controller-packed snapshot at the destination while retaining this shared
// persisted shape.
type AdditionalMount struct {
	Source      string
	Destination string
	Access      MountAccess
}

// MountAccess is how a container sees an attached directory.
type MountAccess string

const (
	// MountAccessRo: the container can read the directory but not change it.
	MountAccessRo MountAccess = "ro"
	// MountAccessCow: the container writes to a private copy-on-write
	// overlay; the host directory never changes.
	MountAccessCow MountAccess = "cow"
	// MountAccessRw: the container writes straight through to the host
	// directory.
	MountAccessRw MountAccess = "rw"
)

// MountAccessAll lists every mode in declaration order.
var MountAccessAll = [3]MountAccess{MountAccessRo, MountAccessCow, MountAccessRw}

// Label is the mode's short name.
func (a MountAccess) Label() string { return string(a) }

// WithoutOverlay is the mode this attachment takes where the host filesystem
// cannot carry a copy-on-write overlay. Read-only is the substitute, because
// the alternative would let the container write through to the host
// directory the user asked to keep unchanged.
//
// This is the one rule for an unavailable overlay: the wizard offers the same
// modes MountAccessOffered lists, and the runtime downgrades a stored mount
// the same way.
func (a MountAccess) WithoutOverlay() MountAccess {
	if a == MountAccessCow {
		return MountAccessRo
	}
	return a
}

// MountAccessOffered lists the modes an attachment may be given, given
// whether the host filesystem can carry the copy-on-write overlay.
func MountAccessOffered(overlayAvailable bool) []MountAccess {
	var offered []MountAccess
	for _, access := range MountAccessAll {
		if overlayAvailable || access.WithoutOverlay() == access {
			offered = append(offered, access)
		}
	}
	return offered
}

// AdditionalMountRepr is the persisted shape. Read-only and copy-on-write
// mounts keep the original `read_only` boolean alone, so archives and API
// payloads that older builds read stay unchanged; only read-write adds
// `access`, which older builds cannot represent.
type AdditionalMountRepr struct {
	Source      string       `json:"source"`
	Destination string       `json:"destination"`
	ReadOnly    bool         `json:"read_only"`
	Access      *MountAccess `json:"access,omitempty"`
}

// MarshalJSON writes AdditionalMountRepr.
func (m AdditionalMount) MarshalJSON() ([]byte, error) {
	repr := AdditionalMountRepr{
		Source:      m.Source,
		Destination: m.Destination,
		ReadOnly:    m.Access == MountAccessRo,
	}
	if m.Access == MountAccessRw {
		access := MountAccessRw
		repr.Access = &access
	}
	return json.Marshal(repr)
}

// UnmarshalJSON reads AdditionalMountRepr, refusing unknown fields.
func (m *AdditionalMount) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var repr AdditionalMountRepr
	if err := decoder.Decode(&repr); err != nil {
		return err
	}
	access := MountAccessCow
	if repr.ReadOnly {
		access = MountAccessRo
	}
	if repr.Access != nil {
		access = *repr.Access
	}
	*m = AdditionalMount{Source: repr.Source, Destination: repr.Destination, Access: access}
	return nil
}

// OverlayUnsupportedFilesystem says why a filesystem cannot host a container
// target's copy-on-write overlay, or false when it can. Unknown types are
// allowed: the overlay is the better mount and only a filesystem known to
// break it is downgraded.
//
// The names are those Linux `stat -f -c %T` and macOS `mount` report,
// matched case-insensitively.
func OverlayUnsupportedFilesystem(filesystem string) (l10n.Text, bool) {
	name := strings.ToLower(strings.TrimSpace(filesystem))
	// FUSE reports the backing driver as `fuse.sshfs`, `fuse.s3fs`, and so
	// on; macFUSE reports itself.
	if name == "fuse" || name == "fuseblk" || strings.HasPrefix(name, "fuse.") || name == "macfuse" || name == "osxfuse" {
		return "FUSE filesystem", true
	}
	switch name {
	case "nfs", "nfs4", "cifs", "smb2", "smb3", "9p", "v9fs", "virtiofs", "ceph",
		"lustre", "afs", "glusterfs", "ocfs2", "gfs", "gfs2", "smbfs", "afpfs", "webdav":
		return "network filesystem", true
	case "msdos", "vfat", "fat", "exfat", "ntfs", "ntfs3":
		return "no POSIX metadata", true
	case "overlayfs":
		return "overlay stacking limit", true
	}
	return "", false
}

// ValidateMountDestination: container destinations cannot use the
// controller or login user's home, and must be safe to put in an engine's
// `--volume` and `--mount` text.
func ValidateMountDestination(path string) error {
	if err := validateMountDestinationPath(path); err != nil {
		return err
	}
	return validateMountPathText(path, "")
}

func validateMountDestinationPath(path string) error {
	if !IsAbsolute(path) || slices.Contains(targetsPathComponents(path), "..") {
		return RefusalUnusablef("additional mount destination must be a safe absolute container path; ~ is not supported")
	}
	return nil
}

// validateMountPathText refuses a path the engines would read as more than a
// path: `:` and `,` separate the fields of `--volume src:dst:mode` and of
// `--mount type=bind,source=...`, and a control character ends or splits the
// argument. A source may start with a Windows drive (`C:\`), whose colon is
// part of the path.
func validateMountPathText(path, drive string) error {
	text := strings.TrimPrefix(path, drive)
	for i := 0; i < len(text); i++ {
		if c := text[i]; c < 0x20 || c == 0x7f || c == ',' || c == ':' {
			return RefusalUnusablef("additional mount path %q contains a control character, ',' or ':', which container engines read as a separator; mount a path without them, for example through a symlink", path)
		}
	}
	return nil
}

// validateMountSource checks the text of a mount source.
func validateMountSource(source string) error {
	drive := ""
	if IsWindowsAbsolute(source) {
		drive = source[:2]
	}
	if err := validateMountPathText(source, drive); err != nil {
		return err
	}
	if slices.Contains(targetsPathComponents(source), "..") {
		return RefusalUnusablef("additional mount source must not contain '..'")
	}
	return nil
}

// ValidateAdditionalMounts checks mounts that are about to be accepted or
// launched: every access mode is a defined one, no path carries text an
// engine would split, and no destination is configured twice. A session
// record is loaded with validateStoredAdditionalMounts instead, so a mount
// saved before these checks cannot make its session unlistable; it is
// checked on Resume, Move and Container Settings saves according to the
// target (ValidateRequestedAdditionalMounts).
func ValidateAdditionalMounts(mounts []AdditionalMount) error {
	return validateAdditionalMounts(mounts, true)
}

// ValidateRequestedAdditionalMounts checks the directories requested on Resume,
// Move or a Container Settings save against the session's saved ones. Where target
// attaches directories, the launch reads every one, so each gets the launch
// checks. A Nitro sandbox attaches none: a directory the session has saved
// stays on its record for a later launch that attaches it, and keeps only the
// structure a stored record keeps. A directory the request adds is accepted
// here, so it gets the launch checks wherever it goes.
func ValidateRequestedAdditionalMounts(target TargetTemplate, saved, requested []AdditionalMount) error {
	if OffersAttachedDirectories(target) {
		return ValidateAdditionalMounts(requested)
	}
	added := slices.DeleteFunc(slices.Clone(requested), func(mount AdditionalMount) bool {
		return slices.Contains(saved, mount)
	})
	if err := ValidateAdditionalMounts(added); err != nil {
		return err
	}
	return validateStoredAdditionalMounts(requested)
}

// validateStoredAdditionalMounts is the structure every stored mount keeps:
// absolute paths and distinct destinations.
func validateStoredAdditionalMounts(mounts []AdditionalMount) error {
	return validateAdditionalMounts(mounts, false)
}

func validateAdditionalMounts(mounts []AdditionalMount, launchable bool) error {
	destinations := map[string]bool{}
	for _, mount := range mounts {
		if !IsAbsoluteOnHostOrTarget(mount.Source) || mount.Source == "" {
			return RefusalUnusablef("additional mount source must be an absolute directory path")
		}
		if err := validateMountDestinationPath(mount.Destination); err != nil {
			return err
		}
		if launchable {
			if !slices.Contains(MountAccessAll[:], mount.Access) {
				return RefusalUnusablef("additional mount access %q is not one of ro, cow or rw", string(mount.Access))
			}
			if err := validateMountSource(mount.Source); err != nil {
				return err
			}
			if err := validateMountPathText(mount.Destination, ""); err != nil {
				return err
			}
		}
		if destinations[mount.Destination] {
			return RefusalUnusablef("additional mount destination %q is configured more than once", mount.Destination)
		}
		destinations[mount.Destination] = true
	}
	return nil
}

// DefaultMountDestination chooses the editable default destination for an
// additional host directory.
func DefaultMountDestination(source string, existing []AdditionalMount) string {
	basename, ok := targetsFileName(source)
	if !ok {
		basename = "mount"
	}
	// A container path: POSIX separators on a Windows controller too.
	const mnt = "/mnt"
	taken := func(candidate string) bool {
		return slices.ContainsFunc(existing, func(mount AdditionalMount) bool {
			return mount.Destination == candidate
		})
	}
	base := Join(mnt, basename)
	if !taken(base) {
		return base
	}
	for number := 2; ; number++ {
		candidate := Join(mnt, fmt.Sprintf("%s-%d", basename, number))
		if !taken(candidate) {
			return candidate
		}
	}
}

// targetsPathComponents splits path into its components as Rust's
// Path::components does for these checks: separators (on Windows, either
// slash) are dropped and `.` components are skipped.
func targetsPathComponents(path string) []string {
	parts := strings.FieldsFunc(path, func(r rune) bool {
		return r == '/' || (runtime.GOOS == "windows" && r == '\\')
	})
	components := parts[:0]
	for _, part := range parts {
		if part != "." {
			components = append(components, part)
		}
	}
	return components
}

// targetsFileName is Rust's Path::file_name: the final component when it is
// a normal, non-empty name rather than `..` or a root.
func targetsFileName(path string) (string, bool) {
	components := targetsPathComponents(path)
	if len(components) == 0 {
		return "", false
	}
	last := components[len(components)-1]
	if last == ".." || (runtime.GOOS == "windows" && strings.HasSuffix(last, ":")) {
		return "", false
	}
	return last, true
}

// CommandExecutor runs target commands. Rust's trait has default methods;
// Go implementers embed CommandExecutorDefaults for the ones that need no
// access to the implementer, and write ExecuteCleanup and
// ExecuteCleanupWithTimeout themselves (the Rust defaults forward to Execute
// and ExecuteCleanup respectively).
type CommandExecutor interface {
	Execute(command *CommandSpec) (CommandOutput, error)

	// ExecuteCleanup bounds cleanup attempts while preserving supervisor
	// cancellation. Durable owners retry interrupted cleanup under the next
	// lifecycle or daemon. Rust default: Execute.
	ExecuteCleanup(command *CommandSpec) (CommandOutput, error)

	// ExecuteCleanupWithTimeout bounds one cleanup attempt by timeout.
	// Executors with shared cancellation continue to honor it, and
	// executor-specific hard limits may cap the requested timeout. Executors
	// without per-call deadlines retain their normal cleanup behavior. Rust
	// default: ExecuteCleanup.
	ExecuteCleanupWithTimeout(command *CommandSpec, timeout time.Duration) (CommandOutput, error)

	// CancellationRequested reports whether the operation supervising this
	// executor has requested cancellation. Test executors and ordinary
	// process execution are not cancellable unless they opt in.
	CancellationRequested() bool

	// StageStarted reports entry into a lifecycle stage. Callers that cover
	// more than one command should hold a ProvisionStageGuard for the whole
	// operation so concurrent stages remain visible between subprocesses.
	StageStarted(stage ProvisionStage)

	// StageFinished reports exit from a lifecycle stage previously passed to
	// StageStarted.
	StageFinished(stage ProvisionStage)

	// NotifyNotice reports a decision an operation made on the user's
	// behalf. This is not a failure: the work continues, and the user is
	// told what changed.
	NotifyNotice(notice l10n.Message)

	// StopBorrowedWorkersBeforeQuiesce stops workers sharing the environment
	// before its owner quiesces.
	StopBorrowedWorkersBeforeQuiesce(ctx context.Context) error

	// ReserveMoveDestination takes ownership after sealing the source and
	// returns the SSH fingerprint from the active capacity reservation,
	// or an empty string when there is no admission for this attempt.
	ReserveMoveDestination() string

	// BeginResumableWork yields daemon admission for interruptible work
	// recoverable after handoff.
	BeginResumableWork() error

	// YieldAdmissionIfResumable releases daemon admission, if this operation
	// holds it and the next daemon restarts the operation from a durable
	// record. Returns whether admission was released; the caller then owes
	// EndResumableWork. For a wait that can take minutes, such as shared
	// target content, so a handoff does not wait for it.
	YieldAdmissionIfResumable() bool

	// ShutdownInterrupted: the daemon is yielding a durable operation to its
	// replacement.
	ShutdownInterrupted() bool

	// EndResumableWork reacquires named control admission before leaving
	// resumable work. It can wait for a handoff to drain, and the handoff
	// waits for every admission, so call it holding no other admission of
	// this lifecycle.
	EndResumableWork(label string) error
	// HoldsUpgradeAdmission reports the current lifecycle grant. It is
	// false during a yield and remains false if readmission fails.
	HoldsUpgradeAdmission() bool

	// ExecuteWithStdin fails when input fails, but the consumer can see EOF
	// first. It must check completeness (size, hash, parsing, or an archive
	// end marker) before committing changes.
	ExecuteWithStdin(command *CommandSpec, input io.Reader) (CommandOutput, error)

	// ExecuteWithoutDeadline runs command with this executor's cancellation
	// but without its deadline, for work a timeout named for another step
	// must not cover. An executor without a deadline runs it as Execute
	// does; one with a deadline drops it and keeps its cancellation.
	// Required, so every executor states which it is.
	ExecuteWithoutDeadline(command *CommandSpec) (CommandOutput, error)

	// ExecuteWithStdinWithoutDeadline is ExecuteWithoutDeadline for a command
	// that reads input.
	ExecuteWithStdinWithoutDeadline(command *CommandSpec, input io.Reader) (CommandOutput, error)

	// CancellationRequestedWithoutDeadline is CancellationRequested as the
	// no-deadline methods see it: a deadline that has passed is not a
	// cancellation.
	CancellationRequestedWithoutDeadline() bool

	// PauseDeadline excludes this scope's wall time from the operation
	// deadline. Required: wrappers forward to their owner; executors with
	// per-command deadlines or no deadline return an empty pause.
	// Cancellation remains active. End the returned pause when the scope
	// ends.
	PauseDeadline() *DeadlinePause
}

// SessionNotice survives the operation. Only public words may reach the
// browser and the cleanup notices API. Diagnostics are private by default.
type SessionNotice struct {
	Words  l10n.Message
	Public bool
}

type SessionNoticeReporter interface {
	ReportSessionNotice(notice SessionNotice)
}

// NotifySessionNotice reports a lasting warning. Executors without a session
// feed use their ordinary notice output.
func NotifySessionNotice(executor CommandExecutor, notice l10n.Message) {
	SessionNotice{Words: notice}.ReportTo(executor)
}

func (notice SessionNotice) ReportTo(executor CommandExecutor) {
	if reporter, ok := executor.(SessionNoticeReporter); ok {
		reporter.ReportSessionNotice(notice)
		return
	}
	executor.NotifyNotice(notice.Words)
}

// CommandExecutorContext shares the executor cancellation and deadline with context-based work.
func CommandExecutorContext(parent context.Context, executor CommandExecutor, purpose string) (context.Context, func(*error)) {
	return commandExecutorContext(parent, executor, purpose, true)
}

// CommandExecutorCancellationContext preserves the executor's cancellation without a per-command bound.
func CommandExecutorCancellationContext(parent context.Context, executor CommandExecutor, purpose string) (context.Context, func(*error)) {
	return commandExecutorContext(parent, executor, purpose, false)
}

func commandExecutorContext(parent context.Context, executor CommandExecutor, purpose string, useBound bool) (context.Context, func(*error)) {
	ctx, cancel := context.WithCancel(parent)
	var timeout time.Duration
	var bounded bool
	switch e := executor.(type) {
	case *CleanupTimeout:
		timeout, bounded = e.timeout, true
	case BoundedProcessExecutor:
		timeout, bounded = e.timeout, true
	case *BoundedProcessExecutor:
		timeout, bounded = e.timeout, true
	}
	if useBound && bounded {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, timeout)
		previous := cancel
		cancel = func() { stop(); previous() }
	}
	done := make(chan struct{})
	// The poller records the cause before cancelling; done publishes it.
	var executorStopped, executorCancelled bool
	go func() {
		defer close(done)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return
			}
			if executor.CancellationRequested() {
				executorStopped = true
				executorCancelled = executor.CancellationRequestedWithoutDeadline()
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return ctx, func(err *error) {
		cancel()
		<-done
		if executorStopped && errors.Is(*err, context.Canceled) {
			if executorCancelled {
				*err = errors.Join(OperationCancelled("operation cancelled"), *err)
			} else {
				*err = errors.Join(fmt.Errorf("%s timed out: %w", purpose, context.DeadlineExceeded), *err)
			}
		}
	}
}

// RunWithCommandExecutorContext runs one context-based operation under the executor's cancellation and bound.
func RunWithCommandExecutorContext(parent context.Context, executor CommandExecutor, purpose string, work func(context.Context) error) (err error) {
	ctx, finish := CommandExecutorContext(parent, executor, purpose)
	defer finish(&err)
	return work(ctx)
}

// CommandFileExecutor is an executor that streams a command's stdout into
// a file itself. Executors without it get the Rust trait's default
// execute_to_file through ExecuteCommandToFile.
type CommandFileExecutor interface {
	ExecuteToFile(command *CommandSpec, output *os.File) (CommandOutput, error)
}

// ExecuteCommandToFile writes command's stdout to output and returns its
// status and stderr (Rust's CommandExecutor::execute_to_file). An executor
// that streams implements CommandFileExecutor; any other runs Execute and
// writes the buffered stdout.
func ExecuteCommandToFile(executor CommandExecutor, command *CommandSpec, output *os.File) (CommandOutput, error) {
	if streaming, ok := executor.(CommandFileExecutor); ok {
		return streaming.ExecuteToFile(command, output)
	}
	result, err := executor.Execute(command)
	if err != nil {
		return result, err
	}
	if err := output.Truncate(0); err != nil {
		return CommandOutput{}, fmt.Errorf("reset command output file: %w", err)
	}
	if _, err := output.Seek(0, io.SeekStart); err != nil {
		return CommandOutput{}, fmt.Errorf("rewind command output file: %w", err)
	}
	if _, err := output.Write(result.Stdout); err != nil {
		return CommandOutput{}, fmt.Errorf("write command output file: %w", err)
	}
	result.Stdout = []byte{}
	return result, nil
}

// CommandExecutorDefaults provides the Rust trait's default methods that do
// not call back into the implementer. Embed it in an executor.
type CommandExecutorDefaults struct {
	// OnNotice forwards decisions to the operation that owns this executor.
	OnNotice func(l10n.Message)
}

func (d CommandExecutorDefaults) NotifyNotice(notice l10n.Message) {
	if d.OnNotice != nil {
		d.OnNotice(notice)
	}
}

func (CommandExecutorDefaults) CancellationRequested() bool                            { return false }
func (CommandExecutorDefaults) StageStarted(ProvisionStage)                            {}
func (CommandExecutorDefaults) StageFinished(ProvisionStage)                           {}
func (CommandExecutorDefaults) StopBorrowedWorkersBeforeQuiesce(context.Context) error { return nil }
func (CommandExecutorDefaults) ReserveMoveDestination() string                         { return "" }
func (CommandExecutorDefaults) BeginResumableWork() error                              { return nil }
func (CommandExecutorDefaults) YieldAdmissionIfResumable() bool                        { return false }
func (CommandExecutorDefaults) ShutdownInterrupted() bool                              { return false }
func (CommandExecutorDefaults) HoldsUpgradeAdmission() bool                            { return true }
func (CommandExecutorDefaults) EndResumableWork(string) error                          { return nil }
func (CommandExecutorDefaults) ExecuteWithStdin(*CommandSpec, io.Reader) (CommandOutput, error) {
	return CommandOutput{}, errors.New("this command executor does not support streamed stdin")
}

// SshStageReporter forwards SSH admission stages through the command's owner
// while the process executor retains cancellation and executes the actual
// master commands.
type SshStageReporter struct {
	CommandExecutorDefaults
	executor CommandExecutor
	observer *CommandObserver
}

func (r *SshStageReporter) ExecuteToFile(command *CommandSpec, output *os.File) (CommandOutput, error) {
	return ExecuteCommandToFile(r.executor, command, output)
}

func (r *SshStageReporter) Execute(command *CommandSpec) (CommandOutput, error) {
	return r.executor.Execute(command)
}

func (r *SshStageReporter) ExecuteCleanup(command *CommandSpec) (CommandOutput, error) {
	return r.Execute(command)
}

func (r *SshStageReporter) ExecuteCleanupWithTimeout(command *CommandSpec, _ time.Duration) (CommandOutput, error) {
	return r.ExecuteCleanup(command)
}

func (r *SshStageReporter) ExecuteWithoutDeadline(command *CommandSpec) (CommandOutput, error) {
	return r.executor.ExecuteWithoutDeadline(command)
}

func (r *SshStageReporter) ExecuteWithStdinWithoutDeadline(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return r.executor.ExecuteWithStdinWithoutDeadline(command, input)
}

func (r *SshStageReporter) CancellationRequested() bool {
	return r.executor.CancellationRequested()
}

func (r *SshStageReporter) CancellationRequestedWithoutDeadline() bool {
	return r.executor.CancellationRequestedWithoutDeadline()
}

func (r *SshStageReporter) PauseDeadline() *DeadlinePause {
	return r.executor.PauseDeadline()
}

func (r *SshStageReporter) StageStarted(stage ProvisionStage) {
	if r.observer != nil {
		r.observer.reportActivity(CommandActivity{Kind: CommandActivityStageStarted, Stage: stage})
		return
	}
	r.executor.StageStarted(stage)
}

func (r *SshStageReporter) StageFinished(stage ProvisionStage) {
	if r.observer != nil {
		r.observer.reportActivity(CommandActivity{Kind: CommandActivityStageFinished, Stage: stage})
		return
	}
	r.executor.StageFinished(stage)
}

// WithoutDeadline is an executor whose commands run without the wrapped
// executor's deadline but still stop when its supervisor cancels. Staging
// work that precedes a timeout-bound command runs on this, so the timeout
// covers only the command it names. Its lifetime also pauses that deadline,
// including gate waits and other staging work that runs no command; call
// End when done (Rust: Drop).
type WithoutDeadline struct {
	executor CommandExecutor
	pause    *DeadlinePause
}

// NewWithoutDeadline wraps executor and pauses its deadline.
func NewWithoutDeadline(executor CommandExecutor) *WithoutDeadline {
	return &WithoutDeadline{executor: executor, pause: executor.PauseDeadline()}
}

// End ends the deadline pause.
func (w *WithoutDeadline) End() { w.pause.End() }

func (w *WithoutDeadline) PauseDeadline() *DeadlinePause { return w.executor.PauseDeadline() }

func (w *WithoutDeadline) CancellationRequestedWithoutDeadline() bool {
	return w.executor.CancellationRequestedWithoutDeadline()
}

func (w *WithoutDeadline) ExecuteWithoutDeadline(command *CommandSpec) (CommandOutput, error) {
	return w.Execute(command)
}

func (w *WithoutDeadline) ExecuteWithStdinWithoutDeadline(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return w.ExecuteWithStdin(command, input)
}

func (w *WithoutDeadline) Execute(command *CommandSpec) (CommandOutput, error) {
	return w.executor.ExecuteWithoutDeadline(command)
}

func (w *WithoutDeadline) ExecuteToFile(command *CommandSpec, output *os.File) (CommandOutput, error) {
	// The lifetime pause also covers streamed output.
	return ExecuteCommandToFile(w.executor, command, output)
}

func (w *WithoutDeadline) ExecuteCleanup(command *CommandSpec) (CommandOutput, error) {
	return w.executor.ExecuteCleanup(command)
}

func (w *WithoutDeadline) ExecuteCleanupWithTimeout(command *CommandSpec, timeout time.Duration) (CommandOutput, error) {
	return w.executor.ExecuteCleanupWithTimeout(command, timeout)
}

// CancellationRequested: the wrapper's whole purpose is to ignore the
// wrapped deadline, so a passed deadline must not read as a cancellation
// here either.
func (w *WithoutDeadline) CancellationRequested() bool {
	return w.executor.CancellationRequestedWithoutDeadline()
}

func (w *WithoutDeadline) StageStarted(stage ProvisionStage)  { w.executor.StageStarted(stage) }
func (w *WithoutDeadline) StageFinished(stage ProvisionStage) { w.executor.StageFinished(stage) }
func (w *WithoutDeadline) NotifyNotice(notice l10n.Message)   { w.executor.NotifyNotice(notice) }

func (w *WithoutDeadline) ReportSessionNotice(notice SessionNotice) {
	notice.ReportTo(w.executor)
}

func (w *WithoutDeadline) StopBorrowedWorkersBeforeQuiesce(context.Context) error { return nil }
func (w *WithoutDeadline) ReserveMoveDestination() string                         { return "" }

func (w *WithoutDeadline) BeginResumableWork() error { return w.executor.BeginResumableWork() }

func (w *WithoutDeadline) YieldAdmissionIfResumable() bool {
	return w.executor.YieldAdmissionIfResumable()
}

func (w *WithoutDeadline) ShutdownInterrupted() bool { return w.executor.ShutdownInterrupted() }

func (w *WithoutDeadline) HoldsUpgradeAdmission() bool { return w.executor.HoldsUpgradeAdmission() }

func (w *WithoutDeadline) EndResumableWork(label string) error {
	return w.executor.EndResumableWork(label)
}

func (w *WithoutDeadline) ExecuteWithStdin(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return w.executor.ExecuteWithStdinWithoutDeadline(command, input)
}

// ShutdownOnly is a view of an executor whose commands stop only when the
// daemon shuts the supervising operation down, never for a person's
// cancellation or the operation's deadline. Cleanup that must finish after a
// person cancels an operation runs on this, so a later daemon handoff still
// interrupts it.
//
// It is the same executor, not a replacement: stage reporting, admission
// callbacks and SSH ownership of the supervisor stay in effect, because each
// command is only marked (CommandSpec.IsShutdownOnly) and the leaf executor
// that runs it applies the narrower cancellation. An executor with no
// cancellation of its own runs such a command as usual. Rust's
// CommandExecutor::shutdown_only returns this view too.
type ShutdownOnly struct {
	executor CommandExecutor
}

// NewShutdownOnly is the shutdown-only view of executor.
func NewShutdownOnly(executor CommandExecutor) *ShutdownOnly {
	return &ShutdownOnly{executor: executor}
}

func shutdownOnlyMarked(command *CommandSpec) *CommandSpec {
	marked := command.Clone()
	marked.shutdownOnly = true
	return &marked
}

func (v *ShutdownOnly) Execute(command *CommandSpec) (CommandOutput, error) {
	return v.executor.Execute(shutdownOnlyMarked(command))
}

func (v *ShutdownOnly) ExecuteToFile(command *CommandSpec, output *os.File) (CommandOutput, error) {
	return ExecuteCommandToFile(v.executor, shutdownOnlyMarked(command), output)
}

func (v *ShutdownOnly) ExecuteCleanup(command *CommandSpec) (CommandOutput, error) {
	return v.executor.ExecuteCleanup(shutdownOnlyMarked(command))
}

func (v *ShutdownOnly) ExecuteCleanupWithTimeout(command *CommandSpec, timeout time.Duration) (CommandOutput, error) {
	return v.executor.ExecuteCleanupWithTimeout(shutdownOnlyMarked(command), timeout)
}

func (v *ShutdownOnly) ExecuteWithStdin(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return v.executor.ExecuteWithStdin(shutdownOnlyMarked(command), input)
}

func (v *ShutdownOnly) ExecuteWithoutDeadline(command *CommandSpec) (CommandOutput, error) {
	return v.executor.ExecuteWithoutDeadline(shutdownOnlyMarked(command))
}

func (v *ShutdownOnly) ExecuteWithStdinWithoutDeadline(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return v.executor.ExecuteWithStdinWithoutDeadline(shutdownOnlyMarked(command), input)
}

// CancellationRequested: the view stops for shutdown only, so a person's
// cancellation and the operation deadline must not read as a reason to stop
// here either.
func (v *ShutdownOnly) CancellationRequested() bool { return v.executor.ShutdownInterrupted() }

func (v *ShutdownOnly) CancellationRequestedWithoutDeadline() bool {
	return v.executor.ShutdownInterrupted()
}

func (v *ShutdownOnly) PauseDeadline() *DeadlinePause { return DeadlinePauseNone() }

func (v *ShutdownOnly) StageStarted(stage ProvisionStage)  { v.executor.StageStarted(stage) }
func (v *ShutdownOnly) StageFinished(stage ProvisionStage) { v.executor.StageFinished(stage) }
func (v *ShutdownOnly) NotifyNotice(notice l10n.Message)   { v.executor.NotifyNotice(notice) }

func (v *ShutdownOnly) ReportSessionNotice(notice SessionNotice) {
	notice.ReportTo(v.executor)
}

func (v *ShutdownOnly) StopBorrowedWorkersBeforeQuiesce(ctx context.Context) error {
	return v.executor.StopBorrowedWorkersBeforeQuiesce(ctx)
}

func (v *ShutdownOnly) ReserveMoveDestination() string { return v.executor.ReserveMoveDestination() }

func (v *ShutdownOnly) BeginResumableWork() error { return v.executor.BeginResumableWork() }

func (v *ShutdownOnly) YieldAdmissionIfResumable() bool {
	return v.executor.YieldAdmissionIfResumable()
}

func (v *ShutdownOnly) ShutdownInterrupted() bool { return v.executor.ShutdownInterrupted() }

func (v *ShutdownOnly) HoldsUpgradeAdmission() bool { return v.executor.HoldsUpgradeAdmission() }

func (v *ShutdownOnly) EndResumableWork(label string) error {
	return v.executor.EndResumableWork(label)
}

// CleanupTimeout is a view of an executor that bounds each command it runs
// by timeout, as ExecuteCleanupWithTimeout does, and otherwise leaves the
// executor's cancellation, reporting and admission as they are. Over
// ShutdownOnly the bound is the only limit besides daemon shutdown. Streamed
// stdin has no per-command cleanup bound and runs as the executor runs it.
type CleanupTimeout struct {
	executor CommandExecutor
	timeout  time.Duration
}

// NewCleanupTimeout is the view of executor that bounds each command by
// timeout, keeping its cancellation, reporting and admission (Rust:
// CommandExecutor::with_cleanup_timeout).
func NewCleanupTimeout(executor CommandExecutor, timeout time.Duration) *CleanupTimeout {
	return &CleanupTimeout{executor: executor, timeout: timeout}
}

func (v *CleanupTimeout) Execute(command *CommandSpec) (CommandOutput, error) {
	return v.executor.ExecuteCleanupWithTimeout(command, v.timeout)
}

func (v *CleanupTimeout) ExecuteCleanup(command *CommandSpec) (CommandOutput, error) {
	return v.Execute(command)
}

func (v *CleanupTimeout) ExecuteCleanupWithTimeout(command *CommandSpec, timeout time.Duration) (CommandOutput, error) {
	return v.executor.ExecuteCleanupWithTimeout(command, timeout)
}

func (v *CleanupTimeout) ExecuteToFile(command *CommandSpec, output *os.File) (CommandOutput, error) {
	return ExecuteCommandToFile(v.executor, command, output)
}

func (v *CleanupTimeout) ExecuteWithStdin(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return v.executor.ExecuteWithStdin(command, input)
}

func (v *CleanupTimeout) ExecuteWithoutDeadline(command *CommandSpec) (CommandOutput, error) {
	return v.executor.ExecuteWithoutDeadline(command)
}

func (v *CleanupTimeout) ExecuteWithStdinWithoutDeadline(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return v.executor.ExecuteWithStdinWithoutDeadline(command, input)
}

func (v *CleanupTimeout) CancellationRequested() bool { return v.executor.CancellationRequested() }

func (v *CleanupTimeout) CancellationRequestedWithoutDeadline() bool {
	return v.executor.CancellationRequestedWithoutDeadline()
}

func (v *CleanupTimeout) PauseDeadline() *DeadlinePause { return v.executor.PauseDeadline() }

func (v *CleanupTimeout) StageStarted(stage ProvisionStage)  { v.executor.StageStarted(stage) }
func (v *CleanupTimeout) StageFinished(stage ProvisionStage) { v.executor.StageFinished(stage) }
func (v *CleanupTimeout) NotifyNotice(notice l10n.Message)   { v.executor.NotifyNotice(notice) }

func (v *CleanupTimeout) ReportSessionNotice(notice SessionNotice) {
	notice.ReportTo(v.executor)
}

func (v *CleanupTimeout) StopBorrowedWorkersBeforeQuiesce(ctx context.Context) error {
	return v.executor.StopBorrowedWorkersBeforeQuiesce(ctx)
}

func (v *CleanupTimeout) ReserveMoveDestination() string { return v.executor.ReserveMoveDestination() }

func (v *CleanupTimeout) BeginResumableWork() error { return v.executor.BeginResumableWork() }

func (v *CleanupTimeout) YieldAdmissionIfResumable() bool {
	return v.executor.YieldAdmissionIfResumable()
}

func (v *CleanupTimeout) ShutdownInterrupted() bool { return v.executor.ShutdownInterrupted() }

func (v *CleanupTimeout) HoldsUpgradeAdmission() bool { return v.executor.HoldsUpgradeAdmission() }

func (v *CleanupTimeout) EndResumableWork(label string) error {
	return v.executor.EndResumableWork(label)
}

// ProvisionStageGuard is a scoped lifecycle-stage report for controller-side
// work or a sequence of commands. Ending the guard reports completion even
// when the work returns early with an error; call End on every path
// (Rust: Drop).
type ProvisionStageGuard struct {
	executor CommandExecutor
	stage    ProvisionStage
}

// NewProvisionStageGuard reports stage as started.
func NewProvisionStageGuard(executor CommandExecutor, stage ProvisionStage) *ProvisionStageGuard {
	executor.StageStarted(stage)
	return &ProvisionStageGuard{executor: executor, stage: stage}
}

// End reports the stage as finished.
func (g *ProvisionStageGuard) End() { g.executor.StageFinished(g.stage) }

// ProcessExecutor runs commands as local processes with no cancellation.
type ProcessExecutor struct {
	CommandExecutorDefaults
}

// withSSHRefusalRetry runs one `ssh` invocation, retrying it when the server
// turned it away before the remote command started.
//
// A refusal means the remote command never started (no byte of its stdout,
// not even the start marker, ever arrived), so re-running the whole
// invocation cannot repeat a side effect, whether or not the command streams
// stdin: nothing of the caller's input is read before the start.
// SshRefusalRetry decides each wait and when to stop: a refusal that
// persists for its time bound fails the command with an error naming the
// causes, for every caller; the caller's cancellation or deadline ends the
// retries sooner.
//
// A command that asks for a shared-connection session leases it on each
// attempt, and the lease tells the ledger what the refusal means
// (SshSessionLease.NoteRefusal). A session turned away by the transport
// usually means its master died, so the retry checks and reopens the master.
// A session refused for `MaxSessions` moves to the next shard of the
// command's walk at once: the walk is the state change that ends that loop,
// so it needs no wait and spends no time.
//
// run receives the leased command and the gate its stdout reader must report
// into (nil when the command prints no start marker).
//
// Commands that are not tagged with a destination run untouched.
func withSSHRefusalRetry(
	command *CommandSpec,
	executor CommandExecutor,
	isCancelled func() bool,
	run func(command *CommandSpec, gate *StartGate) (CommandOutput, error),
) (CommandOutput, error) {
	if command.SSHDestination == nil {
		session, err := command.OpenSSHSession(executor, &SshWalk{})
		if err != nil {
			return CommandOutput{}, err
		}
		return run(session.Command(), nil)
	}
	destination := *command.SSHDestination
	if isCancelled == nil {
		isCancelled = func() bool { return false }
	}
	retry := SshRefusalRetryForCommand(command)
	for {
		session, err := command.OpenSSHSession(executor, retry.Walk())
		if err != nil {
			return CommandOutput{}, err
		}
		output, err := run(session.Command(), session.Gate())
		if err != nil {
			return CommandOutput{}, err
		}
		refusal, walksOn, refused := noteSessionRefusal(session, &output)
		if !refused {
			return decodeSSHOutput(session.Command(), output)
		}
		stderr := targetsLossyText(output.Stderr)
		delay, err := retry.Next(refusal, walksOn, destination, command.Purpose, stderr)
		if err != nil {
			return CommandOutput{}, fmt.Errorf("%s failed: %w", command.Purpose, err)
		}
		if !SleepUnlessCancelled(delay, isCancelled) {
			return CommandOutput{}, fmt.Errorf("%w while %s", ErrOperationCancelled, command.Purpose)
		}
	}
}

// gzipSSHLine wraps a remote command line so stdin arrives gzip-compressed
// and is decompressed for it, or its stdout leaves compressed, or both, run
// by `sh -c`. The line's exit status wins; a failed gzip turns a success
// into a failure, so a truncated stream never passes for a complete one.
func gzipSSHLine(line string, stdin bool, stdout bool) string {
	if stdin {
		line = `_mj_rc=0; exec 3>&1; _mj_gz=$({ { gzip -d 3>&- 4>&-; printf '%s' "$?" >&4; } | ( ` + line + `
) >&3 4>&-; } 4>&1) || _mj_rc=$?; exec 3>&-; [ "$_mj_rc" -eq 0 ] || exit "$_mj_rc"; [ "${_mj_gz:-1}" -eq 0 ] || exit "${_mj_gz:-1}"`
	}
	if stdout {
		line = `_mj_gz=0; exec 3>&1; _mj_rc=$({ { ( ` + line + `
) 3>&- 4>&-; printf '%s' "$?" >&4; } | gzip -c >&3 4>&-; } 4>&1) || _mj_gz=$?; exec 3>&-; [ "${_mj_rc:-1}" -eq 0 ] || exit "${_mj_rc:-1}"; [ "$_mj_gz" -eq 0 ] || exit "$_mj_gz"`
	}
	if stdin || stdout {
		// The wrappers are POSIX sh; the remote login shell may not be.
		return JoinRemoteCommand(WithoutBashOptions([]string{"sh", "-c", line}))
	}
	return line
}

// decodeSSHOutput decompresses the stdout of a command whose stdout left the
// remote side compressed. A stream that does not decode is an error after a
// successful exit, and is returned as it came after a failed one, whose
// stdout may be a plain error.
func decodeSSHOutput(command *CommandSpec, output CommandOutput) (CommandOutput, error) {
	if command.SSHGzipStdout && len(output.Stdout) != 0 {
		// Multi-member decoding also rejects trailing garbage rather than
		// silently accepting a valid first member followed by corrupt bytes.
		var decoded bytes.Buffer
		err := gzipDecodeTo(bytes.NewReader(output.Stdout), &decoded)
		switch {
		case err == nil:
			output.Stdout = decoded.Bytes()
		case output.Status == 0:
			return CommandOutput{}, fmt.Errorf("decode SSH gzip stdout: %w", err)
		}
	}
	return output, nil
}

// gzipDecodeTo is flate2's MultiGzDecoder copied to its end: every member
// is written to sink, and bytes after the last member that are not one are
// an error.
func gzipDecodeTo(compressed io.Reader, sink io.Writer) error {
	reader, err := gzip.NewReader(compressed)
	if err != nil {
		return err
	}
	reader.Multistream(true)
	_, err = io.Copy(sink, reader)
	return err
}

// targetsLossyText is Rust's String::from_utf8_lossy for command output.
func targetsLossyText(data []byte) string {
	return strings.ToValidUTF8(string(data), "�")
}

// noteSessionRefusal classifies a finished command's refusal by the server
// and tells the session's lease what it means. Returns the refusal and
// whether retrying at once can land elsewhere (see
// SshSessionLease.NoteRefusal); ok is false when the command was not
// refused. A command that printed the start marker was not refused, whatever
// its exit status.
func noteSessionRefusal(session *SessionCommand, output *CommandOutput) (refusal SshRefusal, walksOn bool, ok bool) {
	stderr := targetsLossyText(output.Stderr)
	// `scp` exits with a status of its own (normally 1) while relaying the
	// refusal of the `ssh` it runs, and carries no start marker, so only that
	// stderr can tell. Copying again is safe, as with Move's rsync.
	isSCP := session.Command().Program == "scp"
	lease := session.Lease()
	if lease == nil {
		if isSCP {
			refusal, ok = SSHRefusalInStderr(stderr)
		} else {
			refusal, ok = SSHRefusal(output.Status, stderr)
		}
		return refusal, false, ok
	}
	if isSCP {
		if output.Status == 0 {
			return 0, false, false
		}
		refusal, ok = SSHRefusalInStderr(stderr)
	} else {
		refusal, ok = lease.Gate().Refusal(output.Status, stderr)
	}
	if !ok {
		return 0, false, false
	}
	return refusal, lease.NoteRefusal(refusal), true
}

// SleepUnlessCancelled waits out delay, giving up early if the supervising
// operation is cancelled. Returns whether the wait completed.
func SleepUnlessCancelled(delay time.Duration, isCancelled func() bool) bool {
	deadline := time.Now().Add(delay)
	for {
		if isCancelled() {
			return false
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return true
		}
		time.Sleep(min(remaining, 50*time.Millisecond))
	}
}

// FinishedCommand: every process executor finishes a command here: one debug
// line, so a slow launch or resume phase can be attributed from logs instead
// of re-profiled by hand, and one look at a failure for a full disk on the
// target.
func FinishedCommand(command *CommandSpec, started time.Time, status int, stdout, stderr []byte) CommandOutput {
	slog.Debug("target command finished",
		"purpose", command.Purpose,
		"program", command.Program,
		"status", status,
		"elapsed_ms", uint64(time.Since(started).Milliseconds()),
	)
	output := CommandOutput{Status: status, Stdout: stdout, Stderr: stderr}
	observeCommandOutput(command, &output)
	return output
}

// runOnce is one attempt, with no retry of its own.
func (e ProcessExecutor) runOnce(command *CommandSpec, gate *StartGate) (CommandOutput, error) {
	// One path for both executors: the child gets its own process group,
	// output is drained for a bounded time after it exits, and leftover
	// descendants are killed. With no cancellation it only ends when the
	// child does.
	return NewCancellableProcessExecutor(new(atomic.Bool)).runOnce(command, gate)
}

// Both process executors wait for their child, and for the SSH session lease
// before it, off the caller's goroutine's critical path.

func (e ProcessExecutor) PauseDeadline() *DeadlinePause { return DeadlinePauseNone() }

func (e ProcessExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e ProcessExecutor) ExecuteWithoutDeadline(command *CommandSpec) (CommandOutput, error) {
	return e.Execute(command)
}

func (e ProcessExecutor) ExecuteWithStdinWithoutDeadline(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e ProcessExecutor) ExecuteCleanup(command *CommandSpec) (CommandOutput, error) {
	return e.Execute(command)
}

func (e ProcessExecutor) ExecuteCleanupWithTimeout(command *CommandSpec, _ time.Duration) (CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e ProcessExecutor) ExecuteToFile(command *CommandSpec, output *os.File) (CommandOutput, error) {
	return NewCancellableProcessExecutor(new(atomic.Bool)).ExecuteToFile(command, output)
}

func (e ProcessExecutor) Execute(command *CommandSpec) (CommandOutput, error) {
	running := blockingOperationCommand(command)
	defer running.End()
	return withSSHRefusalRetry(command, e, nil, func(command *CommandSpec, gate *StartGate) (CommandOutput, error) {
		return e.runOnce(command, gate)
	})
}

func (e ProcessExecutor) ExecuteWithStdin(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	running := blockingOperationCommand(command)
	defer running.End()
	// The stream is not read until the session has started, so a refused
	// session is retried with the same stream. Plain process execution is not
	// cancellable, so a transfer only ends when the child does.
	return withSSHRefusalRetry(command, e, nil, func(command *CommandSpec, gate *StartGate) (CommandOutput, error) {
		never := func() bool { return false }
		return streamCommandWithStdin(cancellableCommand(command, never), command, input, never, nil, gate, nil)
	})
}

// CommandOutputObserver observes bytes as a supervised command drains them.
// The callback may run concurrently for stdout and stderr, and must finish
// without blocking.
type CommandOutputObserver func(chunk []byte)

// ObservedStdin reports StdinFinished when ended (Rust: Drop).
type ObservedStdin struct {
	observer *CommandObserver
}

func (o *ObservedStdin) end() {
	o.observer.reportActivity(CommandActivity{Kind: CommandActivityStdinFinished})
}

// ProgressWriter writes to a child's stdin, reporting progress to an
// observer in small writes so backpressure exposes progress before a full
// input buffer has drained.
type ProgressWriter struct {
	stdin    io.WriteCloser
	observer *CommandObserver
}

func (w *ProgressWriter) Write(data []byte) (int, error) {
	if w.observer == nil {
		return w.stdin.Write(data)
	}
	// A blocking pipe write can wait for the whole request. Use smaller
	// writes on observed streams so backpressure exposes progress before a
	// full input buffer has drained.
	written := 0
	for written < len(data) {
		chunk := data[written:min(len(data), written+4096)]
		count, err := w.stdin.Write(chunk)
		if count != 0 {
			w.observer.reportActivity(CommandActivity{Kind: CommandActivityStdinBytes, Bytes: count})
		}
		written += count
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// targetsRemoteCancelGrace gives a cooperating remote command time to stop
// its group and clean up after SSH forwards EOF, even when the transport
// itself is unresponsive.
const targetsRemoteCancelGrace = 5 * time.Second

// streamCommandWithStdin streams input into a freshly spawned child and
// collects its output.
//
// Both executors share this one implementation because the pipe edge cases
// are easy to get subtly wrong in a second copy.
//
// isCancelled reports whether the supervising operation wants the transfer
// abandoned; ProcessExecutor passes a check that is never true, which also
// makes the kill path unreachable for it.
//
// With a gate, the command prints a start marker that is stripped from the
// collected stdout, and input is not read, nor anything written to the
// child, until the marker arrives. A session the server refused therefore
// leaves input untouched for the caller to retry with.
//
// abortStdin, when given, wakes an input whose Read blocks: it is called
// when cancellation starts, and when the child exits after stdin streaming
// has started.
func streamCommandWithStdin(
	process *exec.Cmd,
	command *CommandSpec,
	input io.Reader,
	isCancelled func() bool,
	abortStdin func(),
	gate *StartGate,
	observer CommandOutputObserver,
) (CommandOutput, error) {
	started := time.Now()
	if isCancelled() {
		return CommandOutput{}, ErrOperationCancelled
	}
	ownTree := !command.Detaches
	child, stdin, stdout, stderr, err := spawnTargetChild(process, true, ownTree, isCancelled)
	if errors.Is(err, ErrOperationCancelled) {
		return CommandOutput{}, ErrOperationCancelled
	}
	if err != nil {
		return CommandOutput{}, fmt.Errorf("run %s for %s: %w", command.Program, command.Purpose, err)
	}
	defer releaseCommandTree(child, ownTree, command.Detaches)
	// Reader goroutines keep the child's output pipes drained; a child that
	// fills one while nobody reads would block instead of exiting.
	reply := command.streamReply
	var replyObserver CommandOutputObserver
	if reply != nil {
		replyObserver = func(data []byte) {
			if len(data) != 0 {
				reply.observer(data)
			}
			if observer != nil {
				observer(data)
			}
		}
	}
	replyEnded := false
	endReply := func() {
		if !replyEnded && reply != nil && (gate == nil || gate.Phase() == StartPhaseStarted) {
			replyEnded = true
			reply.observer(nil)
		}
	}
	stdoutObserver := replyObserver
	if stdoutObserver == nil {
		stdoutObserver = observer
	}
	stdoutReader := pipeCollectorSpawnObserved(stdout, gate, nil, stdoutObserver)
	defer stdoutReader.close()
	stderrReader := pipeCollectorSpawnObserved(stderr, nil, nil, observer)
	defer stderrReader.close()

	// Pipe writes can block forever when a remote helper stops reading. Keep
	// the writer off the supervising goroutine so cancellation can kill the
	// process group and thereby close the blocked pipe.
	type inputResult struct {
		delivered bool
		err       error
	}
	// On a read error, keep stdin open until the local process group has
	// been terminated. A remote consumer can still see EOF on disconnect.
	var inputFailed atomic.Bool
	childDone := make(chan struct{})
	var childDoneOnce sync.Once
	markChildDone := func() { childDoneOnce.Do(func() { close(childDone) }) }
	defer markChildDone()
	writerDone := make(chan inputResult, 1)
	go func() {
		writerDone <- func() (result inputResult) {
			var progress *ObservedStdin
			// Closing stdin is what ends the transfer for the child: a child
			// that reads to EOF, such as `mj worker restore-checkpoint
			// --spec -`, never exits while the write end is still open. It
			// closes before the progress guard reports the end.
			defer func() {
				stdin.Close() //nolint:errcheck // pipe end: closing it cannot lose data
				if progress != nil {
					progress.end()
				}
			}()
			// Only a command that promised a start marker is waited for.
			if gate != nil && command.ExpectsSSHStartMarker() {
				switch gate.WaitBlocking(isCancelled) {
				case StartWaitStarted:
				case StartWaitEnded:
					// The session ended without starting. Nothing was read,
					// and the exit status says why.
					return inputResult{}
				default:
					return inputResult{err: ErrOperationCancelled}
				}
			}
			// The command stage owns SSH startup and post-EOF work. Start the
			// transfer clock once the writer can send and close stdin before
			// ending the progress guard.
			if command.observer != nil {
				command.observer.reportActivity(CommandActivity{Kind: CommandActivityStdinStarted})
				progress = &ObservedStdin{observer: command.observer}
			}
			var writer io.Writer = &ProgressWriter{stdin: stdin, observer: command.observer}
			// Compression starts only now, after the remote admission, so a
			// refused session reads nothing of input.
			var encoder *gzip.Writer
			if command.SSHGzipStdin {
				encoder, _ = gzip.NewWriterLevel(writer, gzip.BestSpeed)
				writer = encoder
			}
			buffer := make([]byte, 64*1024)
			for {
				// Checking before each chunk makes large checkpoint copies
				// cooperatively cancellable without changing the executor
				// interface. Stdin stays open until the child is gone, so a
				// length-less child never sees EOF after a partial stream.
				if isCancelled() {
					<-childDone
					return inputResult{err: ErrOperationCancelled}
				}
				count, err := input.Read(buffer)
				if count > 0 {
					if _, writeErr := writer.Write(buffer[:count]); writeErr != nil {
						return inputResult{err: fmt.Errorf("stream command input: %w", writeErr)}
					}
				}
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					inputFailed.Store(true)
					<-childDone
					return inputResult{err: fmt.Errorf("read command input: %w", err)}
				}
			}
			if encoder != nil {
				if err := encoder.Close(); err != nil {
					return inputResult{err: fmt.Errorf("finish SSH gzip stdin: %w", err)}
				}
			}
			if command.KeepStdinOpen {
				if progress != nil {
					progress.end()
					progress = nil
				}
				<-childDone
			}
			return inputResult{delivered: true}
		}()
	}()

	var written *inputResult
	writerFinished := func() bool {
		if written != nil {
			return true
		}
		select {
		case result := <-writerDone:
			written = &result
			return true
		default:
			return false
		}
	}
	joinWriter := func() inputResult {
		if written == nil {
			result := <-writerDone
			written = &result
		}
		return *written
	}
	supervise := func() (*os.ProcessState, error) {
		var status *os.ProcessState
		var exitedAt *time.Time
		groupKilled := false
		// Each timed wait says whether the child may have exited, so nothing
		// polls twice; the first pass checks once.
		maybeExited := true
		for {
			if status == nil && (stdoutReader.failed() || stderrReader.failed()) {
				terminateCancellableChild(child, false)
				state, err := child.tryWait()
				if err != nil {
					return nil, fmt.Errorf("reap command after pipe failure: %w", err)
				}
				status = state
			}
			if isCancelled() {
				closeStdinFirst := command.KeepStdinOpen && !command.SSHGzipStdin &&
					(gate == nil || gate.Phase() == StartPhaseStarted)
				if !closeStdinFirst {
					terminateCancellableChild(child, false)
				}
				markChildDone()
				// Nothing reads replies once cancelled: an input waiting for
				// one ends now, so the writer can close stdin.
				endReply()
				if abortStdin != nil {
					abortStdin()
				}
				if closeStdinFirst {
					// The writer closes stdin once the child is marked done;
					// give the command the grace to exit on that EOF.
					deadline := time.Now().Add(targetsRemoteCancelGrace)
					for {
						state, err := child.tryWait()
						if err != nil {
							slog.Warn("wait for command after closing stdin", "error", err, "purpose", command.Purpose)
							terminateCancellableChild(child, false)
							break
						}
						if state != nil {
							break
						}
						remaining := time.Until(deadline)
						if remaining <= 0 {
							terminateCancellableChild(child, false)
							break
						}
						child.waitExit(min(remaining, 25*time.Millisecond))
					}
				}
				joinWriter()
				return nil, fmt.Errorf("%w while %s", ErrOperationCancelled, command.Purpose)
			}
			if inputFailed.Load() {
				terminateCancellableChild(child, false)
				markChildDone()
				endReply()
				result := joinWriter()
				if status != nil && !status.Success() {
					return status, nil
				}
				if result.err != nil {
					return nil, result.err
				}
				return nil, fmt.Errorf("streamed command input failed while %s", command.Purpose)
			}
			if stdoutReader.isFinished() {
				endReply()
			}
			if status == nil && maybeExited {
				state, err := child.tryWait()
				if err != nil {
					terminateCancellableChild(child, false)
					markChildDone()
					if abortStdin != nil {
						abortStdin()
					}
					endReply()
					joinWriter()
					return nil, fmt.Errorf("wait for %s: %w", command.Purpose, err)
				}
				status = state
			}
			// The command completes when its leader exits. Descendants can
			// retain the pipes, so output is collected for a bounded time;
			// then the owned group is terminated, which also releases a
			// writer blocked on a pipe a descendant holds.
			if status != nil {
				if exitedAt == nil {
					now := time.Now()
					exitedAt = &now
				}
				drained := (stdoutReader.isFinished() && stderrReader.isFinished()) ||
					time.Since(*exitedAt) >= targetsIODrainTimeout
				if drained && !writerFinished() && !groupKilled {
					endReply()
					groupKilled = true
					if ownTree {
						child.killTree()
					}
					markChildDone()
					// Unblock an input reader once stdin streaming has
					// actually started; a refused SSH attempt before the
					// start marker must leave input untouched for retry.
					if (gate == nil || gate.Phase() == StartPhaseStarted) && abortStdin != nil {
						abortStdin()
					}
				}
				if drained && writerFinished() {
					return status, nil
				}
			}
			// A reaped child stays reaped; sleep while draining.
			if status != nil {
				time.Sleep(25 * time.Millisecond)
				maybeExited = true
			} else {
				maybeExited = child.waitExit(25 * time.Millisecond)
			}
		}
	}
	status, processErr := supervise()
	markChildDone()
	deadline := time.Now()
	stdoutBytes, err := stdoutReader.finish("stdout", deadline)
	if err != nil {
		return CommandOutput{}, err
	}
	stderrBytes, err := stderrReader.finish("stderr", deadline)
	if err != nil {
		return CommandOutput{}, err
	}
	if processErr != nil {
		return CommandOutput{}, processErr
	}
	delivered := joinWriter()
	if status.Success() {
		// A child that exited first explains the failure through its own
		// status and stderr; the broken pipe that exit caused would only
		// hide it. A successful child must not hide an input error.
		if delivered.err != nil {
			return CommandOutput{}, delivered.err
		}
		if !delivered.delivered {
			return CommandOutput{}, fmt.Errorf("%s exited successfully without reporting that its command started, so its input was never sent", command.Purpose)
		}
	}
	return FinishedCommand(command, started, status.ExitCode(), stdoutBytes, stderrBytes), nil
}

// CancellableProcessExecutor runs commands as local processes in their own
// process groups, stopping them when its supervisor cancels or its deadline
// passes. Copies share cancellation and deadline.
type CancellableProcessExecutor struct {
	CommandExecutorDefaults
	cancelled *atomic.Bool
	token     context.Context
	// shutdown is cancelled when the daemon is stopping the supervising
	// operation. A person's cancellation and the deadline never set it.
	shutdown context.Context
	// shutdownOnly: this executor runs ShutdownOnly commands, so it stops
	// only for shutdown.
	shutdownOnly bool
	// foregroundTerminal is Unix only.
	foregroundTerminal bool
	deadline           *ProcessDeadline
}

// ProcessDeadline is one shared clock that owns both deadline checks and
// nested pause accounting. Its mutex guards every field.
type ProcessDeadline struct {
	mu          sync.Mutex
	expires     time.Time
	timeout     time.Duration
	pausedSince *time.Time
	pauseDepth  int
}

func newProcessDeadline(timeout time.Duration) *ProcessDeadline {
	return &ProcessDeadline{expires: time.Now().Add(timeout), timeout: timeout}
}

// expired must be called with mu held.
func (d *ProcessDeadline) expired() bool {
	now := time.Now()
	if d.pausedSince != nil {
		now = *d.pausedSince
	}
	return !now.Before(d.expires)
}

// DeadlinePause excludes a scope from its owner's deadline, including work
// between commands. Nested or overlapping scopes count their union rather
// than adding time twice. Call End exactly once (Rust: Drop).
type DeadlinePause struct {
	deadline *ProcessDeadline
}

// DeadlinePauseNone: executors with no operation-wide deadline have nothing
// to pause.
func DeadlinePauseNone() *DeadlinePause { return &DeadlinePause{} }

func newDeadlinePause(deadline *ProcessDeadline) *DeadlinePause {
	if deadline != nil {
		deadline.mu.Lock()
		if deadline.pausedSince != nil {
			deadline.pauseDepth++
		} else {
			now := time.Now()
			deadline.pausedSince = &now
			deadline.pauseDepth = 1
		}
		deadline.mu.Unlock()
	}
	return &DeadlinePause{deadline: deadline}
}

// End ends the pause; the deadline moves by the paused time once every
// overlapping pause has ended.
func (p *DeadlinePause) End() {
	deadline := p.deadline
	if deadline == nil {
		return
	}
	p.deadline = nil
	deadline.mu.Lock()
	defer deadline.mu.Unlock()
	if deadline.pausedSince == nil {
		panic("a held deadline pause")
	}
	deadline.pauseDepth--
	if deadline.pauseDepth == 0 {
		deadline.expires = deadline.expires.Add(time.Since(*deadline.pausedSince))
		deadline.pausedSince = nil
	}
}

// ProcessCancellationGuard cancels synchronous executor work when its
// supervising wait ends; call Cancel on every exit path (Rust: Drop).
type ProcessCancellationGuard struct {
	cancelled *atomic.Bool
}

// Cancel requests cancellation (Rust: Drop).
func (g *ProcessCancellationGuard) Cancel() { g.cancelled.Store(true) }

// ExecuteWithStdinObserved feeds input, closes stdin at EOF, and observes
// both output streams while retaining the executor's process-group,
// cancellation and SSH ownership.
func (e CancellableProcessExecutor) ExecuteWithStdinObserved(command *CommandSpec, input io.Reader, observer CommandOutputObserver) (CommandOutput, error) {
	return e.executeWithStdinInner(command, input, nil, observer)
}

// ExecuteWithAbortableStdin feeds input from a blocking source that can be
// woken via abortStdin when cancellation starts or the child exits after
// stdin streaming has started.
func (e CancellableProcessExecutor) ExecuteWithAbortableStdin(command *CommandSpec, input io.Reader, abortStdin func()) (CommandOutput, error) {
	return e.executeWithStdinInner(command, input, abortStdin, nil)
}

func (e CancellableProcessExecutor) executeWithStdinInner(command *CommandSpec, input io.Reader, abortStdin func(), observer CommandOutputObserver) (CommandOutput, error) {
	if twin, ok := e.shutdownOnlyTwin(command); ok {
		return twin.executeWithStdinInner(command, input, abortStdin, observer)
	}
	running := blockingOperationCommand(command)
	defer running.End()
	// The stream is not read until the session has started, so a refused
	// session is retried with the same stream. The child runs in its own
	// process group so cancellation can kill the whole group, which is what
	// releases a writer blocked on a full pipe.
	output, err := withSSHRefusalRetry(command, e, e.IsCancelled, func(command *CommandSpec, gate *StartGate) (CommandOutput, error) {
		return e.withProcess(command, func(process *exec.Cmd) (CommandOutput, error) {
			return streamCommandWithStdin(process, command, input, e.IsCancelled, abortStdin, gate, observer)
		})
	})
	return output, e.describeCancellation(command, err)
}

// CancellationFlag is the flag that cancels this executor.
func (e CancellableProcessExecutor) CancellationFlag() *atomic.Bool {
	return e.cancelled
}

// CancelOnDrop returns a guard that cancels this executor when cancelled.
func (e CancellableProcessExecutor) CancelOnDrop() *ProcessCancellationGuard {
	return &ProcessCancellationGuard{cancelled: e.cancelled}
}

// NewCancellableProcessExecutor builds an executor cancelled by cancelled.
func NewCancellableProcessExecutor(cancelled *atomic.Bool) CancellableProcessExecutor {
	return CancellableProcessExecutor{cancelled: cancelled}
}

// WithForegroundTerminal uses the supervising login's cancellation for
// blocking preparation. Interactive account shells need foreground terminal
// ownership even though their output is captured and cancellation owns
// their group (Unix only).
func (e CancellableProcessExecutor) WithForegroundTerminal() CancellableProcessExecutor {
	e.foregroundTerminal = true
	return e
}

// WithCancellation also cancels when ctx is done (Rust: a CancellationToken).
func (e CancellableProcessExecutor) WithCancellation(ctx context.Context) CancellableProcessExecutor {
	e.token = ctx
	return e
}

// WithShutdownCancellation names the context the supervising operation
// cancels when the daemon stops it (Rust: a CancellationToken). ShutdownOnly
// commands stop for this context alone.
func (e CancellableProcessExecutor) WithShutdownCancellation(ctx context.Context) CancellableProcessExecutor {
	e.shutdown = ctx
	return e
}

func (e CancellableProcessExecutor) shutdownRequested() bool {
	return e.shutdown != nil && e.shutdown.Err() != nil
}

// shutdownOnlyTwin is this executor as it runs a ShutdownOnly command:
// ignoring a person's cancellation and the operation deadline, sharing
// everything else, SSH ownership included. False when it already is that.
func (e CancellableProcessExecutor) shutdownOnlyTwin(command *CommandSpec) (CancellableProcessExecutor, bool) {
	if !command.shutdownOnly || e.shutdownOnly {
		return CancellableProcessExecutor{}, false
	}
	twin := e
	twin.cancelled = new(atomic.Bool)
	twin.token = nil
	twin.shutdownOnly = true
	twin.deadline = nil
	return twin, true
}

// cleanupExecutor is the executor a cleanup of command bounds with its own
// deadline.
func (e CancellableProcessExecutor) cleanupExecutor(command *CommandSpec) CancellableProcessExecutor {
	if twin, ok := e.shutdownOnlyTwin(command); ok {
		return twin
	}
	return e
}

// IsCancelled reports cancellation by shutdown, token, flag or deadline.
func (e CancellableProcessExecutor) IsCancelled() bool {
	if e.IsCancelledWithoutDeadline() {
		return true
	}
	if e.deadline == nil {
		return false
	}
	e.deadline.mu.Lock()
	defer e.deadline.mu.Unlock()
	return e.deadline.expired()
}

// IsCancelledWithoutDeadline reports whether the supervisor, not the
// deadline, has asked to stop.
func (e CancellableProcessExecutor) IsCancelledWithoutDeadline() bool {
	return e.shutdownRequested() || (e.token != nil && e.token.Err() != nil) || e.cancelled.Load()
}

// CancellableProcessExecutorWithTimeout builds an executor bounded by one
// deadline (Rust: CancellableProcessExecutor::with_timeout).
func CancellableProcessExecutorWithTimeout(timeout time.Duration) CancellableProcessExecutor {
	return CancellableProcessExecutor{cancelled: new(atomic.Bool), deadline: newProcessDeadline(timeout)}
}

// WithDeadline bounds an existing flag-based executor with a deadline, so a
// wedged child becomes a reported failure instead of running forever.
func (e CancellableProcessExecutor) WithDeadline(timeout time.Duration) CancellableProcessExecutor {
	e.deadline = newProcessDeadline(timeout)
	return e
}

// targetsSeconds formats a duration in seconds as Rust's `{}` prints an f64:
// the shortest text that reads back as the same value, with no exponent.
func targetsSeconds(duration time.Duration) string {
	return strconv.FormatFloat(duration.Seconds(), 'f', -1, 64)
}

// ErrOperationCancelled identifies an operation stopped by cancellation.
var ErrOperationCancelled = errors.New("operation cancelled")

// CancellationOnlyError reports whether err consists solely of cancellation
// errors (context.Canceled or ErrOperationCancelled). A joined error is
// cancellation-only only if every constituent is cancellation.
func CancellationOnlyError(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) != 0 {
			for _, child := range children {
				if !CancellationOnlyError(child) {
					return false
				}
			}
			return true
		}
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		if child := wrapped.Unwrap(); child != nil {
			return CancellationOnlyError(child)
		}
	}
	return errors.Is(err, ErrOperationCancelled) || errors.Is(err, context.Canceled)
}

// OperationCancelled retains an existing cancellation message and its identity.
func OperationCancelled(message string) error {
	return &cancelledOperationError{message: message}
}

type cancelledOperationError struct {
	message string
	cause   error
}

func (e *cancelledOperationError) Error() string        { return e.message }
func (e *cancelledOperationError) Unwrap() error        { return e.cause }
func (e *cancelledOperationError) Is(target error) bool { return target == ErrOperationCancelled }

func (e CancellableProcessExecutor) cancellationError(purpose string) error {
	if e.cancelled.Load() || e.shutdownRequested() {
		return fmt.Errorf("%w while %s", ErrOperationCancelled, purpose)
	}
	if e.token != nil {
		if cause := e.token.Err(); cause != nil {
			return &cancelledOperationError{
				message: "operation cancelled while " + purpose,
				cause:   cause,
			}
		}
	}
	if e.deadline != nil {
		e.deadline.mu.Lock()
		expired := e.deadline.expired()
		timeout := e.deadline.timeout
		e.deadline.mu.Unlock()
		if expired {
			return fmt.Errorf("timed out after %s s while %s", targetsSeconds(timeout), purpose)
		}
	}
	return fmt.Errorf("%w while %s", ErrOperationCancelled, purpose)
}

func (e CancellableProcessExecutor) checkCancelled(purpose string) error {
	if e.IsCancelled() {
		return e.cancellationError(purpose)
	}
	return nil
}

// describeCancellation replaces an "operation cancelled" error with the
// executor's cancellation message.
func (e CancellableProcessExecutor) describeCancellation(command *CommandSpec, err error) error {
	if err == nil || !e.IsCancelled() {
		return err
	}
	if errors.Is(err, ErrOperationCancelled) {
		return e.cancellationError(command.Purpose)
	}
	return err
}

func configuredCommand(command *CommandSpec) *exec.Cmd {
	command = command.OnThisHost()
	process := exec.Command(command.Program, command.Args...)
	if command.arg0 != nil && runtime.GOOS != "windows" {
		process.Args[0] = *command.arg0
	}
	if command.ClearEnv || len(command.Env) > 0 || len(command.EnvRemove) > 0 {
		process.Env = command.ChildEnvironment()
	}
	// As Rust's Command does, a PATH given to the child is also where its
	// program is looked up.
	if path, ok := LookupEnvironment(command.Env, "PATH"); ok && !strings.ContainsAny(command.Program, `/\`) {
		if resolved, found := LookPathIn(command.Program, path); found {
			process.Path = resolved
			process.Err = nil
		}
	}
	if socket, ok := SSHChildSocket(command); ok {
		process.Env = withSSHAuthSock(process.Env, socket)
	}
	if command.Cwd != nil {
		process.Dir = *command.Cwd
	}
	return process
}

// withSSHAuthSock is Rust's Command::env("SSH_AUTH_SOCK", socket) layered
// over env: a nil env inherits this process's environment (appending to a nil
// env would give the child only the socket, wiping PATH, HOME and the rest),
// and any existing SSH_AUTH_SOCK entry is replaced rather than duplicated.
func withSSHAuthSock(env []string, socket string) []string {
	if env == nil {
		env = os.Environ()
	}
	windows := runtime.GOOS == "windows"
	replaced := make([]string, 0, len(env)+1)
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if name == "SSH_AUTH_SOCK" || (windows && strings.EqualFold(name, "SSH_AUTH_SOCK")) {
			continue
		}
		replaced = append(replaced, entry)
	}
	return append(replaced, "SSH_AUTH_SOCK="+socket)
}

// ChildEnvironment is the environment list of the process this command starts:
// this process's unless ClearEnv, with Env set and EnvRemove removed. Call it
// on what OnThisHost returned.
func (c *CommandSpec) ChildEnvironment() []string {
	var inherited []string
	if !c.ClearEnv {
		inherited = os.Environ()
	}
	return ChildEnvironmentForTarget(inherited, c.Env, c.EnvRemove, ThisMachineOS())
}

// CaptureCommand builds a local command for the capture helpers. Only
// callers that own the child's process group may start a new session.
func (c *CommandSpec) CaptureCommand(ownGroup bool) *exec.Cmd {
	process := configuredCommand(c)
	if ownGroup {
		targetsSetProcessGroup(process, c.withoutTerminal)
	}
	return process
}

// cancellableCommand is command as the executors start it. cancelled ends what
// preparing the start has to run first.
func cancellableCommand(command *CommandSpec, cancelled func() bool) *exec.Cmd {
	process := configuredCommand(command)
	ApplyLocalPodmanConnection(process, command, cancelled)
	targetsSetProcessGroup(process, command.withoutTerminal)
	return process
}

// targetChild is a spawned command and the goroutine that reaps it. tree
// holds what the command starts when the caller owns it: on Unix the
// command's process group, on Windows the job object it was started in.
type targetChild struct {
	process *exec.Cmd
	tree    targetTree
	exited  chan struct{}
	state   *os.ProcessState
	err     error
}

// spawnTargetChild starts process with piped stdout and stderr, and piped
// stdin when stdin is true (otherwise the null device). It returns the
// parent's ends of the pipes. With ownTree the caller stops whatever the
// command starts, through child.killTree and child.releaseTree. A start that
// is still entering its working directory when isCancelled turns true fails
// with ErrOperationCancelled, and the command does not run.
func spawnTargetChild(process *exec.Cmd, stdin bool, ownTree bool, isCancelled func() bool) (child *targetChild, input, stdout, stderr *os.File, err error) {
	child, input, stdout, stderr, err = startPipedTarget(process, stdin, ownTree, isCancelled)
	if err == nil {
		go func() {
			child.reap()
			close(child.exited)
		}()
	}
	return
}

func (c *targetChild) reap() {
	err := c.process.Wait()
	c.state = c.process.ProcessState
	if c.state == nil {
		c.err = err
	}
}

// startPipedTarget leaves the wait to the caller, so an owner that must
// keep the group ID reserved can observe exit before reaping.
func startPipedTarget(process *exec.Cmd, stdin bool, ownTree bool, isCancelled func() bool) (child *targetChild, input, stdout, stderr *os.File, err error) {
	var parentEnds, childEnds []*os.File
	closeAll := func(files []*os.File) {
		for _, file := range files {
			file.Close() //nolint:errcheck // pipe end: closing it cannot lose data
		}
	}
	pipe := func(open func() (*os.File, *os.File, error)) (read, write *os.File, err error) {
		read, write, err = open()
		if err == nil {
			parentEnds = append(parentEnds, read, write)
		}
		return read, write, err
	}
	fail := func(err error) (*targetChild, *os.File, *os.File, *os.File, error) {
		closeAll(parentEnds)
		return nil, nil, nil, nil, err
	}
	process.Stdin = nil
	if stdin {
		read, write, err := pipe(os.Pipe)
		if err != nil {
			return fail(err)
		}
		process.Stdin = read
		input = write
		childEnds = append(childEnds, read)
	}
	stdoutRead, stdoutWrite, err := pipe(outputPipe)
	if err != nil {
		return fail(err)
	}
	stderrRead, stderrWrite, err := pipe(outputPipe)
	if err != nil {
		return fail(err)
	}
	process.Stdout = stdoutWrite
	process.Stderr = stderrWrite
	childEnds = append(childEnds, stdoutWrite, stderrWrite)
	tree, err := startTargetProcess(process, ownTree, isCancelled)
	if err != nil {
		return fail(err)
	}
	// The child holds its own copies now; the parent's would keep the pipes
	// open past the child's exit.
	closeAll(childEnds)
	child = &targetChild{process: process, tree: tree, exited: make(chan struct{})}
	return child, input, stdoutRead, stderrRead, nil
}

func (c *targetChild) pid() int { return c.process.Process.Pid }

// releaseCommandTree runs when the executor is done with a command. A command
// that owns its tree ends it. A detached command's tree outlives the command
// only when the command exited successfully; after a failure, a signal or an
// abandoned wait, nothing it started is wanted, so the tree is ended as for
// any other command. A detached command is not given a Windows job object, so
// there releasing the tree does nothing.
func releaseCommandTree(child *targetChild, ownTree, detaches bool) {
	if ownTree || (detaches && !child.exitedSuccessfully()) {
		child.releaseTree()
	}
}

// exitedSuccessfully reports whether the child has exited with status 0.
func (c *targetChild) exitedSuccessfully() bool {
	select {
	case <-c.exited:
		return c.state != nil && c.state.Success()
	default:
		return false
	}
}

// tryWait is the child's exit status once it has been reaped, without
// waiting for it.
func (c *targetChild) tryWait() (*os.ProcessState, error) {
	select {
	case <-c.exited:
		return c.state, c.err
	default:
		return nil, nil
	}
}

// waitExit sleeps up to timeout, returning early once the child exits.
// Returns whether the child may have exited.
func (c *targetChild) waitExit(timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.exited:
		return true
	case <-timer.C:
		return false
	}
}

// targetsIODrainTimeout is how long a command's output may keep arriving
// after its leader exits. A backgrounded descendant inherits the output
// pipes and can hold them open for its whole life, although the command it
// was started by is finished. The same bound as Codex's
// `IO_DRAIN_TIMEOUT_MS`. The owned process group is terminated once this
// drain ends.
const targetsIODrainTimeout = 2 * time.Second

// PipeCollector collects one child pipe on its own goroutine. Stopping it
// drops the goroutine's end of the pipe, so a descendant that keeps the pipe
// open cannot hold the reader past the drain.
type PipeCollector struct {
	mu    sync.Mutex
	bytes []byte
	pipe  *os.File
	task  PipeTask
}

// PipeTask is the reader goroutine: running until done is closed, then
// finished with err.
type PipeTask struct {
	done chan struct{}
	err  error
}

func pipeCollectorSpawn(pipe *os.File) *PipeCollector {
	return pipeCollectorSpawnScanning(pipe, nil)
}

// pipeCollectorSpawnScanning collects a session's stdout. With a gate the
// start marker is removed from the front, the first byte reports the
// session's start, and the end of the pipe reports that it ended; the gate
// settles however the goroutine stops.
func pipeCollectorSpawnScanning(pipe *os.File, gate *StartGate) *PipeCollector {
	return pipeCollectorSpawnOutput(pipe, gate, nil)
}

func pipeCollectorSpawnOutput(pipe *os.File, gate *StartGate, output *os.File) *PipeCollector {
	return pipeCollectorSpawnObserved(pipe, gate, output, nil)
}

func pipeCollectorSpawnObserved(pipe *os.File, gate *StartGate, output *os.File, observer CommandOutputObserver) *PipeCollector {
	collector := &PipeCollector{pipe: pipe, task: PipeTask{done: make(chan struct{})}}
	go func() {
		defer close(collector.task.done)
		// Stopping drops this end of the pipe.
		defer pipe.Close() //nolint:errcheck // pipe end: closing it cannot lose data
		var scan *StartScan
		if gate != nil {
			scan = NewStartScan()
		}
		deliver := func(data []byte) error {
			if observer != nil {
				observer(data)
			}
			if output != nil {
				_, err := output.Write(data)
				return err
			}
			collector.mu.Lock()
			collector.bytes = append(collector.bytes, data...)
			collector.mu.Unlock()
			return nil
		}
		chunk := make([]byte, 8192)
		var passed []byte
		err := func() error {
			for {
				count, err := pipe.Read(chunk)
				if count > 0 {
					data := chunk[:count]
					if scan != nil {
						passed = passed[:0]
						if scan.Push(data, &passed) {
							gate.MarkStarted()
						}
						data = passed
					}
					if err := deliver(data); err != nil {
						return err
					}
				}
				switch {
				case err == nil:
				case errors.Is(err, io.EOF), errors.Is(err, os.ErrClosed):
					// The end of the stream, or close.
					return nil
				default:
					return err
				}
			}
		}()
		if err == nil && scan != nil {
			passed = passed[:0]
			scan.Finish(&passed)
			err = deliver(passed)
		}
		if gate != nil {
			gate.MarkEnded()
		}
		collector.task.err = err
	}()
	return collector
}

func (c *PipeCollector) isFinished() bool {
	select {
	case <-c.task.done:
		return true
	default:
		return false
	}
}

func (c *PipeCollector) join() {
	<-c.task.done
}

// failed: a finished reader owns its one result. The supervisor observes
// failure before waiting for a child that may otherwise keep working
// forever.
func (c *PipeCollector) failed() bool {
	return c.isFinished() && c.task.err != nil
}

// finish waits for end of stream until deadline, then stops the reader and
// returns everything it collected.
func (c *PipeCollector) finish(stream string, deadline time.Time) ([]byte, error) {
	if wait := time.Until(deadline); wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-c.task.done:
		case <-timer.C:
		}
		timer.Stop()
	}
	c.close()
	c.join()
	if c.task.err != nil {
		return nil, fmt.Errorf("read command %s: %w", stream, c.task.err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	collected := c.bytes
	c.bytes = nil
	if collected == nil {
		collected = []byte{}
	}
	return collected, nil
}

// close stops the reader (Rust: Drop) by closing its end of the pipe, which
// ends its current read. It is the only thing that interrupts a read, so no
// read is cancelled while its output is still wanted: on Windows, output a
// command writes at the moment a read is cancelled can be lost, with no error
// to the command or to the reader.
func (c *PipeCollector) close() {
	_ = c.pipe.Close() // the reader may have closed it already
}

// terminateCancellableChild ends the child and its process group, and reaps the
// child. It asks the group to end first, and kills what is left of it after
// captureStopGrace: a killed Git leaves its lock files behind (#2509). When the
// children are preserved, only the child is killed.
func terminateCancellableChild(child *targetChild, preserveChildren bool) {
	if !preserveChildren {
		NewProcessGroupGuard(child.pid()).Terminate()
	}
	targetsKillChild(child, preserveChildren)
	<-child.exited
	if child.err != nil {
		slog.Warn("could not reap cancelled command", "pid", child.pid(), "error", child.err)
	}
}

// runOnce is one attempt, with no retry of its own. A gate makes the attempt
// read the start marker from stdout and report the session's start.
func (e CancellableProcessExecutor) runOnce(command *CommandSpec, gate *StartGate) (CommandOutput, error) {
	return e.runOnceOutput(command, gate, nil)
}

// ExecuteToFile streams stdout into a file, retaining the shared
// cancellation, process-group, and SSH refusal/start-marker semantics.
// Returned stdout is empty.
func (e CancellableProcessExecutor) ExecuteToFile(command *CommandSpec, output *os.File) (CommandOutput, error) {
	if twin, ok := e.shutdownOnlyTwin(command); ok {
		return twin.ExecuteToFile(command, output)
	}
	if command.KeepStdinOpen || command.sensitiveStdin != nil {
		return CommandOutput{}, errors.New("file-output commands cannot carry buffered or retained stdin")
	}
	running := blockingOperationCommand(command)
	defer running.End()
	result, err := withSSHRefusalRetry(command, e, e.IsCancelled, func(command *CommandSpec, gate *StartGate) (CommandOutput, error) {
		if err := output.Truncate(0); err != nil {
			return CommandOutput{}, fmt.Errorf("reset command output file: %w", err)
		}
		if _, err := output.Seek(0, io.SeekStart); err != nil {
			return CommandOutput{}, fmt.Errorf("rewind command output file: %w", err)
		}
		if !command.SSHGzipStdout {
			return e.runOnceOutput(command, gate, output)
		}
		// The compressed stream lands in a file of its own and is decoded
		// into output once, after the command ends.
		compressed, err := subprocessAnonymousFile()
		if err != nil {
			return CommandOutput{}, fmt.Errorf("create compressed SSH output: %w", err)
		}
		defer compressed.Close() //nolint:errcheck // unnamed scratch file, already read back
		result, err := e.runOnceOutput(command, gate, compressed)
		if err != nil {
			return CommandOutput{}, err
		}
		info, err := compressed.Stat()
		if err != nil {
			return CommandOutput{}, err
		}
		if info.Size() == 0 {
			return result, nil
		}
		if _, err := compressed.Seek(0, io.SeekStart); err != nil {
			return CommandOutput{}, err
		}
		if decodeErr := gzipDecodeTo(compressed, output); decodeErr != nil {
			if result.Status == 0 {
				return CommandOutput{}, fmt.Errorf("decode SSH gzip file output: %w", decodeErr)
			}
			// A failed command's stdout may be a plain error: keep it as it
			// came.
			if err := output.Truncate(0); err != nil {
				return CommandOutput{}, err
			}
			if _, err := output.Seek(0, io.SeekStart); err != nil {
				return CommandOutput{}, err
			}
			if _, err := compressed.Seek(0, io.SeekStart); err != nil {
				return CommandOutput{}, err
			}
			if _, err := io.Copy(output, compressed); err != nil {
				return CommandOutput{}, err
			}
		}
		return result, nil
	})
	return result, e.describeCancellation(command, err)
}

// withProcess keeps terminal ownership through child cleanup on every
// execution path.
func (e CancellableProcessExecutor) withProcess(command *CommandSpec, run func(*exec.Cmd) (CommandOutput, error)) (CommandOutput, error) {
	process := cancellableCommand(command, e.IsCancelled)
	if e.foregroundTerminal && runtime.GOOS != "windows" {
		foreground, err := foregroundGroupPrepare(process)
		if err != nil {
			return CommandOutput{}, err
		}
		if foreground != nil {
			defer foreground.Close()
		}
	}
	return run(process)
}

func (e CancellableProcessExecutor) runOnceOutput(command *CommandSpec, gate *StartGate, output *os.File) (CommandOutput, error) {
	return e.withProcess(command, func(process *exec.Cmd) (CommandOutput, error) {
		return e.captureProcess(process, command, gate, output)
	})
}

func (e CancellableProcessExecutor) captureProcess(process *exec.Cmd, command *CommandSpec, gate *StartGate, output *os.File) (CommandOutput, error) {
	if command.sensitiveStdin != nil || command.KeepStdinOpen {
		// Owned bytes, so each attempt gets its own reader.
		var input *bytes.Reader
		if command.sensitiveStdin != nil {
			input = bytes.NewReader(command.sensitiveStdin.bytes)
		} else {
			input = bytes.NewReader(nil)
		}
		return streamCommandWithStdin(process, command, input, e.IsCancelled, nil, gate, nil)
	}
	started := time.Now()
	if err := e.checkCancelled(command.Purpose); err != nil {
		return CommandOutput{}, err
	}
	if command.untilOwnerExits {
		if gate != nil || output != nil {
			return CommandOutput{}, errors.New("a command that ends with this process cannot use a start marker or an output file")
		}
		ctx, stop := ContextCancelledWhen(context.Background(), e.IsCancelled)
		defer stop()
		captured, err := CaptureUntilOwnerExits(ctx, process, math.MaxInt)
		if err != nil {
			if ctx.Err() != nil {
				return CommandOutput{}, e.cancellationError(command.Purpose)
			}
			return CommandOutput{}, fmt.Errorf("run %s for %s: %w", command.Program, command.Purpose, err)
		}
		return FinishedCommand(command, started, captured.Status.ExitCode(), captured.Stdout, captured.Stderr), nil
	}
	ownTree := !command.Detaches && !command.preserveChildrenOnCancel
	child, _, stdout, stderr, err := spawnTargetChild(process, false, ownTree, e.IsCancelled)
	if errors.Is(err, ErrOperationCancelled) {
		return CommandOutput{}, e.cancellationError(command.Purpose)
	}
	if err != nil {
		return CommandOutput{}, fmt.Errorf("run %s for %s: %w", command.Program, command.Purpose, err)
	}
	defer releaseCommandTree(child, ownTree, command.Detaches)
	stdoutReader := pipeCollectorSpawnOutput(stdout, gate, output)
	defer stdoutReader.close()
	stderrReader := pipeCollectorSpawn(stderr)
	defer stderrReader.close()
	var status *os.ProcessState
	var exitedAt *time.Time
	// Each timed wait says whether the child may have exited, so nothing
	// polls twice; the first pass checks once.
	maybeExited := true
	for {
		if status == nil && (stdoutReader.failed() || stderrReader.failed()) {
			terminateCancellableChild(child, command.preserveChildrenOnCancel)
			state, err := child.tryWait()
			if err != nil {
				return CommandOutput{}, fmt.Errorf("reap command after pipe failure: %w", err)
			}
			status = state
		}
		if e.IsCancelled() {
			terminateCancellableChild(child, command.preserveChildrenOnCancel)
			deadline := time.Now().Add(targetsIODrainTimeout)
			for _, stream := range []struct {
				name   string
				reader *PipeCollector
			}{{"stdout", stdoutReader}, {"stderr", stderrReader}} {
				if _, err := stream.reader.finish(stream.name, deadline); err != nil {
					slog.Warn("cancelled command reader failed", "stream", stream.name, "error", err)
				}
			}
			return CommandOutput{}, e.cancellationError(command.Purpose)
		}
		if status == nil && maybeExited {
			state, err := child.tryWait()
			if err != nil {
				return CommandOutput{}, fmt.Errorf("wait for %s: %w", command.Purpose, err)
			}
			status = state
		}
		// The command completes when its leader exits. Descendants can
		// retain the pipes, so output is collected for a bounded time.
		if status != nil {
			if exitedAt == nil {
				now := time.Now()
				exitedAt = &now
			}
			if (stdoutReader.isFinished() && stderrReader.isFinished()) ||
				time.Since(*exitedAt) >= targetsIODrainTimeout {
				break
			}
		}
		// A reaped child stays reaped; sleep while draining.
		if status != nil {
			time.Sleep(25 * time.Millisecond)
			maybeExited = true
		} else {
			maybeExited = child.waitExit(25 * time.Millisecond)
		}
	}
	deadline := time.Now()
	stdoutBytes, err := stdoutReader.finish("stdout", deadline)
	if err != nil {
		return CommandOutput{}, err
	}
	stderrBytes, err := stderrReader.finish("stderr", deadline)
	if err != nil {
		return CommandOutput{}, err
	}
	return FinishedCommand(command, started, status.ExitCode(), stdoutBytes, stderrBytes), nil
}

func (e CancellableProcessExecutor) PauseDeadline() *DeadlinePause {
	return newDeadlinePause(e.deadline)
}

func (e CancellableProcessExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.IsCancelledWithoutDeadline()
}

func (e CancellableProcessExecutor) ExecuteCleanup(command *CommandSpec) (CommandOutput, error) {
	return e.cleanupExecutor(command).WithDeadline(15 * time.Second).Execute(command)
}

func (e CancellableProcessExecutor) ExecuteCleanupWithTimeout(command *CommandSpec, timeout time.Duration) (CommandOutput, error) {
	return e.cleanupExecutor(command).WithDeadline(timeout).Execute(command)
}

func (e CancellableProcessExecutor) CancellationRequested() bool { return e.IsCancelled() }

func (e CancellableProcessExecutor) ShutdownInterrupted() bool { return e.shutdownRequested() }

func (e CancellableProcessExecutor) ExecuteWithoutDeadline(command *CommandSpec) (CommandOutput, error) {
	e.deadline = nil
	return e.Execute(command)
}

func (e CancellableProcessExecutor) ExecuteWithStdinWithoutDeadline(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	e.deadline = nil
	return e.ExecuteWithStdin(command, input)
}

func (e CancellableProcessExecutor) Execute(command *CommandSpec) (CommandOutput, error) {
	if twin, ok := e.shutdownOnlyTwin(command); ok {
		return twin.Execute(command)
	}
	running := blockingOperationCommand(command)
	defer running.End()
	output, err := withSSHRefusalRetry(command, e, e.IsCancelled, func(command *CommandSpec, gate *StartGate) (CommandOutput, error) {
		return e.runOnce(command, gate)
	})
	return output, e.describeCancellation(command, err)
}

func (e CancellableProcessExecutor) ExecuteWithStdin(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return e.ExecuteWithStdinObserved(command, input, nil)
}

// CommandTimedOut: a command supervised by BoundedProcessExecutor did not
// finish before its deadline. Callers use errors.As to tell a hung probe
// apart from a command that could not be started at all.
type CommandTimedOut struct {
	Program string
	Purpose string
	Timeout time.Duration
}

func (e *CommandTimedOut) Error() string {
	return fmt.Sprintf("`%s` did not answer within %d seconds while trying to %s",
		e.Program, uint64(e.Timeout/time.Second), e.Purpose)
}

// BoundedProcessExecutor runs every command with its own deadline.
//
// CancellableProcessExecutorWithTimeout bounds a whole operation from a
// single shared deadline, which suits one provisioning run. Prerequisite
// probes are different: each one is expected to answer quickly, and a wedged
// socket or blackholed network must not stall the probes that follow it. A
// timeout here names the probe that hung, so the caller can report it the
// same way it reports any other probe failure.
type BoundedProcessExecutor struct {
	CommandExecutorDefaults
	timeout time.Duration
}

// NewBoundedProcessExecutor bounds each command by timeout.
func NewBoundedProcessExecutor(timeout time.Duration) BoundedProcessExecutor {
	return BoundedProcessExecutor{timeout: timeout}
}

func (e BoundedProcessExecutor) PauseDeadline() *DeadlinePause { return DeadlinePauseNone() }

func (e BoundedProcessExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

// ExecuteWithoutDeadline: this executor's only bound is its deadline and it
// has no cancellation, so without the deadline it is a plain process.
func (e BoundedProcessExecutor) ExecuteWithoutDeadline(command *CommandSpec) (CommandOutput, error) {
	return ProcessExecutor{}.Execute(command)
}

func (e BoundedProcessExecutor) ExecuteWithStdinWithoutDeadline(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return ProcessExecutor{}.ExecuteWithStdin(command, input)
}

func (e BoundedProcessExecutor) withProbeTimeout(command *CommandSpec, run func(executor CancellableProcessExecutor) (CommandOutput, error)) (CommandOutput, error) {
	executor := CancellableProcessExecutorWithTimeout(e.timeout)
	output, err := run(executor)
	if err != nil && executor.IsCancelled() {
		return output, &CommandTimedOut{Program: command.Program, Purpose: command.Purpose, Timeout: e.timeout}
	}
	return output, err
}

func (e BoundedProcessExecutor) ExecuteToFile(command *CommandSpec, output *os.File) (CommandOutput, error) {
	return e.withProbeTimeout(command, func(executor CancellableProcessExecutor) (CommandOutput, error) {
		return executor.ExecuteToFile(command, output)
	})
}

func (e BoundedProcessExecutor) Execute(command *CommandSpec) (CommandOutput, error) {
	return e.withProbeTimeout(command, func(executor CancellableProcessExecutor) (CommandOutput, error) {
		return executor.Execute(command)
	})
}

func (e BoundedProcessExecutor) ExecuteCleanup(command *CommandSpec) (CommandOutput, error) {
	return e.Execute(command)
}

// ExecuteCleanupWithTimeout: this executor's configured timeout is a hard
// per-command cap; the call-specific cleanup timeout can only make the
// attempt shorter.
func (e BoundedProcessExecutor) ExecuteCleanupWithTimeout(command *CommandSpec, timeout time.Duration) (CommandOutput, error) {
	return CancellableProcessExecutorWithTimeout(min(e.timeout, timeout)).Execute(command)
}

func (e BoundedProcessExecutor) ExecuteWithStdin(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return CancellableProcessExecutorWithTimeout(e.timeout).ExecuteWithStdin(command, input)
}

// CommandPlan is an ordered list of commands with a description.
type CommandPlan struct {
	Description string        `json:"description"`
	Commands    []CommandSpec `json:"commands"`
}

// MarshalJSON writes Commands as [] when empty, as serde does.
func (p CommandPlan) MarshalJSON() ([]byte, error) {
	type plain CommandPlan
	if p.Commands == nil {
		p.Commands = []CommandSpec{}
	}
	return json.Marshal(plain(p))
}

// ValidateInheritedEnvironmentName: environment inherited through a shell
// must be an assignment identifier.
func ValidateInheritedEnvironmentName(name string) error {
	valid := name != ""
	for index := 0; valid && index < len(name); index++ {
		b := name[index]
		valid = b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (index > 0 && b >= '0' && b <= '9')
	}
	if !valid {
		return errors.New("invalid inherited environment variable name")
	}
	return nil
}

// CommandStep is one argv-only operation in an ordered shell batch.
type CommandStep struct {
	argv             []string
	purpose          string
	acceptedStatuses []int
	cleanup          bool
	bestEffort       bool
	// copiesIntoContainer: the step is a command marked IntoContainer.
	copiesIntoContainer bool
}

// NewCommandStep runs argv for purpose, accepting status 0.
func NewCommandStep(purpose string, argv []string) CommandStep {
	return CommandStep{argv: append([]string{}, argv...), purpose: purpose, acceptedStatuses: []int{0}}
}

// CommandStepOf is command as a step of a script on a container's host. When a
// copy into the container fails, the script ends with 1, so that the status 125
// of a script marked InContainer still says that the engine failed.
// StepScriptError reports the copy's own status.
func CommandStepOf(purpose string, command CommandSpec) CommandStep {
	step := NewCommandStep(purpose, WithEngineArgv(append([]string{command.Program}, command.Args...)))
	step.copiesIntoContainer = command.errorPaths == containerErrorPaths
	return step
}

// AcceptedStatuses replaces the statuses that count as success.
func (s CommandStep) AcceptedStatuses(statuses ...int) CommandStep {
	s.acceptedStatuses = append([]int{}, statuses...)
	return s
}

// Cleanup runs on shell exit, including when an earlier operation failed.
func (s CommandStep) Cleanup() CommandStep {
	s.cleanup = true
	return s
}

// BestEffortCleanup reports a cleanup failure to the caller without failing
// the batch. Callers must log StepScriptWarnings even when execution failed.
func (s CommandStep) BestEffortCleanup() CommandStep {
	s.cleanup = true
	s.bestEffort = true
	return s
}

// StepScript builds one `sh -c` argv. Local decisions and transport
// selection stay with the caller; only these already-decided operations run
// in the script.
func StepScript(steps []CommandStep) []string {
	var script strings.Builder
	for index, step := range steps {
		quoted := make([]string, len(step.argv))
		for i, arg := range step.argv {
			quoted[i] = PosixQuote(arg)
		}
		statuses := make([]string, len(step.acceptedStatuses))
		for i, status := range step.acceptedStatuses {
			statuses[i] = strconv.Itoa(status)
		}
		purpose := targetsJSONString(step.purpose)
		marker := "MJ_STEP_FAILED"
		returned := `"$mj_status"`
		if step.copiesIntoContainer {
			returned = "1"
		}
		if step.bestEffort {
			marker = "MJ_STEP_WARNING"
			returned = "0"
		}
		fmt.Fprintf(&script,
			"mj_step_%d() {\n( %s )\nmj_status=$?\ncase $mj_status in %s) return 0;; esac\nprintf '\\n%s %d %%s %%s\\n' \"$mj_status\" %s >&2\nreturn %s\n}\n",
			index, strings.Join(quoted, " "), strings.Join(statuses, "|"), marker, index, PosixQuote(purpose), returned)
	}
	if slices.ContainsFunc(steps, func(step CommandStep) bool { return step.cleanup }) {
		script.WriteString("mj_cleanup() {\nmj_original=$?\ntrap - EXIT HUP INT TERM\n")
		for index, step := range steps {
			if step.cleanup {
				fmt.Fprintf(&script, "mj_step_%d\nmj_result=$?\nif [ \"$mj_original\" -eq 0 ]; then mj_original=$mj_result; fi\n", index)
			}
		}
		script.WriteString("exit \"$mj_original\"\n}\ntrap mj_cleanup EXIT\ntrap 'exit 129' HUP\ntrap 'exit 130' INT\ntrap 'exit 143' TERM\n")
	}
	for index, step := range steps {
		if !step.cleanup {
			fmt.Fprintf(&script, "mj_step_%d || exit $?\n", index)
		}
	}
	script.WriteString("exit 0\n")
	return []string{"sh", "-c", script.String(), "mj-steps"}
}

// targetsJSONString is value as a JSON string, as serde_json writes it:
// HTML characters are not escaped.
func targetsJSONString(value string) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		panic(fmt.Sprintf("serialize step purpose: %v", err))
	}
	return strings.TrimSuffix(buffer.String(), "\n")
}

// StepScriptError decodes the first failed step, preserving its stderr and
// original purpose. The marker includes JSON-escaped purpose text so
// transports and serialized plans need no extra metadata, including for
// purposes containing newlines.
func StepScriptError(output *CommandOutput) (string, bool) {
	if output.Status == 0 {
		return "", false
	}
	var failure *struct {
		status  int
		purpose string
	}
	var detail []string
	for _, line := range targetsLines(targetsLossyText(output.Stderr)) {
		if status, purpose, ok := parseStepMarker(line, "MJ_STEP_FAILED "); ok {
			if failure == nil {
				failure = &struct {
					status  int
					purpose string
				}{status, purpose}
			}
		} else if _, _, ok := parseStepMarker(line, "MJ_STEP_WARNING "); !ok {
			detail = append(detail, line)
		}
	}
	if failure == nil {
		return "", false
	}
	return fmt.Sprintf("%s failed with status %d: %s", failure.purpose, failure.status,
		RedactGitDiagnostic(strings.TrimSpace(strings.Join(detail, "\n")))), true
}

// targetsLines splits text into lines as Rust's str::lines does: on `\n`,
// dropping a `\r` before it, with no empty final line after a trailing
// newline.
func targetsLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// StepScriptWarnings are failures of cleanup steps marked best-effort.
// Always inspect these before checking the command result, so an earlier
// failure cannot hide cleanup errors.
func StepScriptWarnings(output *CommandOutput) []string {
	lines := targetsLines(targetsLossyText(output.Stderr))
	var detailLines []string
	for _, line := range lines {
		if !strings.HasPrefix(line, "MJ_STEP_") {
			detailLines = append(detailLines, line)
		}
	}
	detail := RedactGitDiagnostic(strings.TrimSpace(strings.Join(detailLines, "\n")))
	warnings := []string{}
	for _, line := range lines {
		if status, purpose, ok := parseStepMarker(line, "MJ_STEP_WARNING "); ok {
			warnings = append(warnings, fmt.Sprintf("%s failed with status %d: %s", purpose, status, detail))
		}
	}
	return warnings
}

func parseStepMarker(line, prefix string) (status int, purpose string, ok bool) {
	rest, found := strings.CutPrefix(line, prefix)
	if !found {
		return 0, "", false
	}
	fields := strings.SplitN(rest, " ", 3)
	if len(fields) != 3 {
		return 0, "", false
	}
	if _, err := strconv.ParseUint(fields[0], 10, 64); err != nil {
		return 0, "", false
	}
	parsed, err := strconv.ParseInt(fields[1], 10, 32)
	if err != nil {
		return 0, "", false
	}
	// Only a JSON string is a purpose; Go would read `null` as empty.
	if !strings.HasPrefix(strings.TrimLeft(fields[2], " \t\r\n"), `"`) {
		return 0, "", false
	}
	if err := json.Unmarshal([]byte(fields[2]), &purpose); err != nil {
		return 0, "", false
	}
	return int(parsed), purpose, true
}

// ProvideTargetEnvironmentSecret supplies one container environment value
// without placing it in the Podman/SSH argument vector. See
// ProvideTargetEnvironmentSecrets.
func (p *CommandPlan) ProvideTargetEnvironmentSecret(target *TargetsTargetTemplate, name, value string) error {
	return p.ProvideTargetEnvironmentSecrets(target, [][2]string{{name, value}})
}

// ProvideTargetEnvironmentSecrets supplies container environment values
// (name, value pairs) without placing them in the Podman/SSH argument
// vector. The target launcher reads one value per line from stdin, exports
// each, and the container engine is asked to inherit it by name
// (`--env NAME`).
func (p *CommandPlan) ProvideTargetEnvironmentSecrets(target *TargetsTargetTemplate, secrets [][2]string) error {
	if len(secrets) == 0 {
		return errors.New("no secret environment values to supply")
	}
	var readAndExport strings.Builder
	var input []byte
	var names []string
	for index, secret := range secrets {
		name, value := secret[0], secret[1]
		names = append(names, name)
		if err := ValidateInheritedEnvironmentName(name); err != nil {
			return err
		}
		for _, earlier := range secrets[:index] {
			if earlier[0] == name {
				return fmt.Errorf("secret environment variable %s is supplied twice", name)
			}
		}
		if strings.ContainsAny(value, "\n\r") {
			return errors.New("secret environment value cannot contain a newline")
		}
		fmt.Fprintf(&readAndExport, "IFS= read -r %s || exit 1; export %s; ", name, name)
		input = append(input, value...)
		input = append(input, '\n')
	}
	index := slices.IndexFunc(p.Commands, func(command CommandSpec) bool { return command.CreatesTarget })
	if index < 0 {
		return errors.New("provisioning plan has no target creation command")
	}
	command := &p.Commands[index]
	switch target.Kind {
	case TargetsTargetTemplateLocalPodman, TargetsTargetTemplateLocalDocker, TargetsTargetTemplateAppleContainer:
		program := command.Program
		command.Program = "sh"
		args := command.Args
		command.Args = append([]string{"-c", readAndExport.String() + `exec "$@"`, "mj-secret-env", program}, args...)
		// A Windows controller reads the values before its host steps, or
		// before running the program.
		steps := command.windowsHost
		if len(steps) == 0 {
			steps = []HostStep{HostExec{Run: append([]string{program}, args...)}}
		}
		command.windowsHost = append([]HostStep{HostReadSecrets{Names: names}}, steps...)
	case TargetsTargetTemplateSshPodman, TargetsTargetTemplateSshDocker,
		TargetsTargetTemplateSshAppleContainer, TargetsTargetTemplateSshNitro:
		if len(command.Args) == 0 {
			return errors.New("remote container command has no SSH command argument")
		}
		last := len(command.Args) - 1
		command.Args[last] = readAndExport.String() + "exec " + command.Args[last]
	default:
		return errors.New("target does not support inherited container environment")
	}
	command.sensitiveStdin = &SensitiveCommandInput{bytes: input}
	return nil
}

// Execute runs the plan's commands in order, failing at the first failure.
func (p *CommandPlan) Execute(executor CommandExecutor) ([]CommandOutput, error) {
	outputs := make([]CommandOutput, 0, len(p.Commands))
	for i := range p.Commands {
		command := &p.Commands[i]
		output, err := executor.Execute(command)
		if err != nil {
			return nil, err
		}
		checked, err := CheckedCommandOutput(command, output)
		if err != nil {
			return nil, err
		}
		outputs = append(outputs, checked)
	}
	return outputs, nil
}

// ExecuteConcurrent executes the plan the same way Execute does, except that
// commands sharing a CommandSpec.ParallelGroup marker and appearing
// consecutively in Commands run concurrently as one batch.
//
// A batch starts only once every earlier command has succeeded, and a batch
// that fails reports the first failure in plan order regardless of which
// command finished first — the same fail-fast contract Execute provides
// between individual commands. The executor must be safe for concurrent
// use.
func (p *CommandPlan) ExecuteConcurrent(executor CommandExecutor) ([]CommandOutput, error) {
	outputs := make([]CommandOutput, 0, len(p.Commands))
	index := 0
	for index < len(p.Commands) {
		group := p.Commands[index].ParallelGroup
		end := index + 1
		if group != nil {
			for end < len(p.Commands) && p.Commands[end].ParallelGroup != nil && *p.Commands[end].ParallelGroup == *group {
				end++
			}
		}
		batch := p.Commands[index:end]
		if len(batch) == 1 {
			output, err := executor.Execute(&batch[0])
			if err != nil {
				return nil, err
			}
			checked, err := CheckedCommandOutput(&batch[0], output)
			if err != nil {
				return nil, err
			}
			outputs = append(outputs, checked)
		} else {
			type result struct {
				output CommandOutput
				err    error
			}
			results := make([]result, len(batch))
			var wait sync.WaitGroup
			for i := range batch {
				wait.Add(1)
				go func() {
					defer wait.Done()
					defer func() {
						if payload := recover(); payload != nil {
							panicked := async.CapturePanic(payload)
							slog.Error("concurrent command thread panicked", "panic", panicked.Error(), "stack", panicked.Stack)
							results[i] = result{err: fmt.Errorf("concurrent command thread panicked: %s", CommandThreadPanicMessage(payload))}
						}
					}()
					output, err := executor.Execute(&batch[i])
					results[i] = result{output: output, err: err}
				}()
			}
			wait.Wait()
			for i, result := range results {
				if result.err != nil {
					return nil, result.err
				}
				checked, err := CheckedCommandOutput(&batch[i], result.output)
				if err != nil {
					return nil, err
				}
				outputs = append(outputs, checked)
			}
		}
		index = end
	}
	return outputs, nil
}

// SplitAtTargetCreation splits the plan around the command that creates the
// session's target: the commands through that one, then the commands that
// run against a target which already exists.
//
// A plan that creates nothing — an existing project directory, say — splits
// into nothing, so a caller never arms a teardown for a target it did not
// bring into existence.
func (p *CommandPlan) SplitAtTargetCreation() (creation, remainder CommandPlan, ok bool) {
	for index, command := range p.Commands {
		if command.CreatesTarget {
			creation = CommandPlan{Description: p.Description, Commands: append([]CommandSpec{}, p.Commands[:index+1]...)}
			remainder = CommandPlan{Description: p.Description, Commands: append([]CommandSpec{}, p.Commands[index+1:]...)}
			return creation, remainder, true
		}
	}
	return CommandPlan{}, CommandPlan{}, false
}

// LogCommandWarnings emits a WARN log if a command succeeded with non-empty
// stderr and opted in.
func LogCommandWarnings(command *CommandSpec, output *CommandOutput) {
	if command.WarnOnStderr && !command.SensitiveOutput {
		warning := strings.TrimSpace(targetsLossyText(output.Stderr))
		if warning != "" {
			slog.Warn("command succeeded with warnings", "purpose", command.Purpose, "stderr", RedactGitDiagnostic(warning))
		}
	}
}

// CdiGpuRemediationHint is what to do when Podman cannot find the NVIDIA CDI
// specification, or "" when the failure is something else.
func CdiGpuRemediationHint(stderr string) string {
	stderr = ASCIILowercase(stderr)
	if strings.Contains(stderr, "cdi") && strings.Contains(stderr, "nvidia.com/gpu") {
		return "\nHint: generate the NVIDIA CDI specification on the container host with: sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml"
	}
	return ""
}

// CheckedCommandOutput fails the same way CommandPlan.Execute does for a
// non-zero exit status; kept as a shared helper so ExecuteConcurrent reports
// identical error text.
func CheckedCommandOutput(command *CommandSpec, output CommandOutput) (CommandOutput, error) {
	stderr := targetsLossyText(output.Stderr)
	hint := CdiGpuRemediationHint(stderr)
	if message, failed := StepScriptError(&output); failed {
		return CommandOutput{}, errors.New(message + hint)
	}
	if output.Status != 0 {
		return CommandOutput{}, fmt.Errorf("%s failed with status %d: %s%s", command.Purpose, output.Status,
			RedactGitDiagnostic(strings.TrimRightFunc(stderr, unicode.IsSpace)), hint)
	}
	LogCommandWarnings(command, &output)
	return output, nil
}

// CommandThreadPanicMessage describes a recovered panic payload for error
// context.
func CommandThreadPanicMessage(payload any) string {
	switch message := payload.(type) {
	case string:
		return message
	case error:
		return message.Error()
	default:
		return "non-string panic payload"
	}
}

// HostSnapshotExactRefs is the internal namespace used to carry an exact
// checkout selection from a host snapshot into an ordinary clone without
// borrowing the snapshot's objects.
const HostSnapshotExactRefs = "refs/mj/host-snapshot-exact"

// RepositorySpec is one repository of a project bundle.
type RepositorySpec struct {
	// URL is the network clone URL. Managed workspaces require a configured
	// remote.
	URL         *string  `json:"url"`
	PushURLs    []string `json:"push_urls,omitempty"`
	Destination string   `json:"destination"`
	GitRef      *string  `json:"git_ref"`
	// Reference is a read-only bare repository mounted into the target for
	// Git object reuse. For a host-only source the snapshot is required and
	// serves the clone. With HistoryCutoff, it holds only the cutoff commits
	// and ancestors.
	Reference *string `json:"reference,omitempty"`
	// HistoryCutoff starts the checkout with these commits and their
	// ancestors only. It has no `origin` remote and retains the base ref when
	// present.
	HistoryCutoff *HistoryCutoff `json:"history_cutoff,omitempty"`
}

// HistoryCutoff names the commits a checkout created without later history
// may hold, with their ancestors. See RepositorySpec.HistoryCutoff.
type HistoryCutoff struct {
	// Head is the commit the checkout starts at, detached.
	Head string `json:"head"`
	// Base is the diff base when it is not Head. The checkout keeps it
	// reachable as `refs/mj/base`, because it need not be an ancestor of
	// Head.
	Base *string `json:"base,omitempty"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does.
func (c *HistoryCutoff) UnmarshalJSON(data []byte) error {
	type plain HistoryCutoff
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var decoded plain
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*c = HistoryCutoff(decoded)
	return nil
}

// HistoryCutoffBaseRef is the ref the checkout keeps the base at, which is
// also the base's name in a clone-cache cutoff repository.
const HistoryCutoffBaseRef = "refs/mj/base"

// Commits is Head, then the base when there is one.
func (c *HistoryCutoff) Commits() []string {
	if c.Base == nil {
		return []string{c.Head}
	}
	return []string{c.Head, *c.Base}
}

// Validate requires lowercase full object IDs and a base distinct from the
// head.
func (c *HistoryCutoff) Validate() error {
	for _, commit := range c.Commits() {
		if !IsObjectID(commit) || strings.ToLower(commit) != commit {
			return fmt.Errorf("history cutoff commit %q is not a lowercase full object ID", commit)
		}
	}
	if c.Base != nil && *c.Base == c.Head {
		return errors.New("history cutoff base repeats its head")
	}
	return nil
}

// ProjectBundleSpec is the repositories of one isolated project.
type ProjectBundleSpec struct {
	Primary      string           `json:"primary"`
	Repositories []RepositorySpec `json:"repositories"`
}

// MarshalJSON writes Repositories as [] when empty, as serde does.
func (s ProjectBundleSpec) MarshalJSON() ([]byte, error) {
	type plain ProjectBundleSpec
	if s.Repositories == nil {
		s.Repositories = []RepositorySpec{}
	}
	return json.Marshal(plain(s))
}

// Validate checks the bundle's paths, remotes and primary repository.
func (s *ProjectBundleSpec) Validate() error {
	if err := ValidateRelativePath(s.Primary); err != nil {
		return err
	}
	if len(s.Repositories) == 0 {
		return errors.New("a project bundle must contain at least one repository")
	}
	destinations := map[string]bool{}
	for _, repository := range s.Repositories {
		if err := ValidateRelativePath(repository.Destination); err != nil {
			return err
		}
		url := repository.URL
		if url == nil || strings.TrimSpace(*url) == "" || strings.HasPrefix(*url, "-") {
			return errors.New("isolated repositories require a network Git remote; configure a remote or use a raw local session")
		}
		if err := ValidateNetworkURL(*url); err != nil {
			return err
		}
		for _, pushURL := range repository.PushURLs {
			if err := ValidateNetworkURL(pushURL); err != nil {
				return err
			}
		}
		if repository.GitRef != nil {
			return errors.New("git_ref is no longer supported; remove it to start from the remote's default branch")
		}
		if repository.HistoryCutoff != nil {
			if err := repository.HistoryCutoff.Validate(); err != nil {
				return err
			}
		}
		if destinations[repository.Destination] {
			return fmt.Errorf("duplicate repository destination %s", repository.Destination)
		}
		destinations[repository.Destination] = true
	}
	if !destinations[s.Primary] {
		return errors.New("primary repository is not present in the bundle")
	}
	return nil
}

// TargetsPodmanWorkspaceStorageKind names a TargetsPodmanWorkspaceStorage
// variant (serde tag "kind", snake_case).
type TargetsPodmanWorkspaceStorageKind string

const (
	TargetsPodmanWorkspaceStoragePodmanVolume TargetsPodmanWorkspaceStorageKind = "podman_volume"
	// TargetsPodmanWorkspaceStorageHostHelper carries Root and Helper.
	TargetsPodmanWorkspaceStorageHostHelper TargetsPodmanWorkspaceStorageKind = "host_helper"
	// TargetsPodmanWorkspaceStorageContainerLayer is the default; the empty
	// kind means it too.
	TargetsPodmanWorkspaceStorageContainerLayer TargetsPodmanWorkspaceStorageKind = "container_layer"
)

// TargetsPodmanWorkspaceStorage is where a Podman target keeps a session's
// workspace (Rust: targets::PodmanWorkspaceStorage). The zero value is the
// Rust default, container_layer.
type TargetsPodmanWorkspaceStorage struct {
	Kind   TargetsPodmanWorkspaceStorageKind
	Root   string
	Helper []string
}

// EffectiveKind is Kind with the zero value read as container_layer.
func (s TargetsPodmanWorkspaceStorage) EffectiveKind() TargetsPodmanWorkspaceStorageKind {
	if s.Kind == "" {
		return TargetsPodmanWorkspaceStorageContainerLayer
	}
	return s.Kind
}

// MarshalJSON writes serde's internally tagged form.
func (s TargetsPodmanWorkspaceStorage) MarshalJSON() ([]byte, error) {
	kind := s.EffectiveKind()
	if kind == TargetsPodmanWorkspaceStorageHostHelper {
		helper := s.Helper
		if helper == nil {
			helper = []string{}
		}
		return json.Marshal(struct {
			Kind   TargetsPodmanWorkspaceStorageKind `json:"kind"`
			Root   string                            `json:"root"`
			Helper []string                          `json:"helper"`
		}{kind, s.Root, helper})
	}
	return json.Marshal(struct {
		Kind TargetsPodmanWorkspaceStorageKind `json:"kind"`
	}{kind})
}

// UnmarshalJSON reads serde's internally tagged form.
func (s *TargetsPodmanWorkspaceStorage) UnmarshalJSON(data []byte) error {
	var wire struct {
		Kind   TargetsPodmanWorkspaceStorageKind `json:"kind"`
		Root   *string                           `json:"root"`
		Helper *[]string                         `json:"helper"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	switch wire.Kind {
	case TargetsPodmanWorkspaceStoragePodmanVolume, TargetsPodmanWorkspaceStorageContainerLayer:
		*s = TargetsPodmanWorkspaceStorage{Kind: wire.Kind}
	case TargetsPodmanWorkspaceStorageHostHelper:
		if wire.Root == nil {
			return errors.New("missing field `root`")
		}
		if wire.Helper == nil {
			return errors.New("missing field `helper`")
		}
		*s = TargetsPodmanWorkspaceStorage{Kind: wire.Kind, Root: *wire.Root, Helper: *wire.Helper}
	default:
		return fmt.Errorf("unknown variant `%s` of PodmanWorkspaceStorage", wire.Kind)
	}
	return nil
}

// TargetsContainerTemplate is a container target's settings as an execution
// plan needs them (Rust: targets::ContainerTemplate).
type TargetsContainerTemplate struct {
	Gpus             *string                       `json:"gpus,omitempty"`
	ShmSize          *string                       `json:"shm_size,omitempty"`
	Image            string                        `json:"image"`
	PullPolicy       ImagePullPolicy               `json:"pull_policy"`
	ExtraRunArgs     []string                      `json:"extra_run_args"`
	WorkspaceStorage TargetsPodmanWorkspaceStorage `json:"workspace_storage"`
	// BuildCache holds per-target mbx build cache overrides, carried from the
	// user configuration so cache resolution can read them off a runtime
	// target.
	BuildCache *TargetBuildCache `json:"build_cache"`
}

// MarshalJSON writes ExtraRunArgs as [] when empty, as serde does.
func (t TargetsContainerTemplate) MarshalJSON() ([]byte, error) {
	type plain TargetsContainerTemplate
	if t.ExtraRunArgs == nil {
		t.ExtraRunArgs = []string{}
	}
	return json.Marshal(plain(t))
}

// UnmarshalJSON applies serde's defaults: a missing pull_policy is Auto.
func (t *TargetsContainerTemplate) UnmarshalJSON(data []byte) error {
	type plain TargetsContainerTemplate
	decoded := plain{PullPolicy: ImagePullPolicyAuto}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*t = TargetsContainerTemplate(decoded)
	return nil
}

// Resolve is how fresh this target wants its image, with Auto read from the
// image reference. This is the freshness the background refresher acts on.
func (p ImagePullPolicy) Resolve(image string) ImagePullPolicy {
	if !p.isAuto() {
		return p
	}
	if imageIsDigestPinned(image) {
		return ImagePullPolicyMissing
	}
	if imageIsRemote(image) && imageUsesLatestTag(image) {
		return ImagePullPolicyNewer
	}
	return ImagePullPolicyMissing
}

// AtLaunch is how fresh a launch insists on being. Auto never pulls here:
// the daemon refreshes remote `:latest` images on its own schedule, so a
// session starts from the cached image instead of blocking a launch on a
// multi-gigabyte download. An explicit policy still means what it says.
func (p ImagePullPolicy) AtLaunch(image string) ImagePullPolicy {
	if p.isAuto() {
		return ImagePullPolicyMissing
	}
	return p.Resolve(image)
}

// Describe is DescribeIn in this process's language.
func (p ImagePullPolicy) Describe(image string) string { return p.DescribeIn(l10n.Current(), image) }

// DescribeIn is what this policy does to image, in the words a settings screen
// can show. Auto is derived rather than an alias, so it names the launch
// behavior and the background refresh it implies, from the same image
// reading Resolve uses. It is in l's language; only settings show it.
func (p ImagePullPolicy) DescribeIn(l l10n.Localizer, image string) string {
	switch p {
	case ImagePullPolicyAlways:
		return l.T("Pull every launch")
	case ImagePullPolicyNewer:
		return l.T("Pull when the registry is newer")
	case ImagePullPolicyMissing:
		return l.T("Pull only if missing")
	case ImagePullPolicyNever:
		return l.T("Never pull")
	case ImagePullPolicyAuto, "": // the zero value is Rust's default, Auto
		if p.Resolve(image) == ImagePullPolicyNewer {
			return l.T("Pull if missing at launch; refresh :latest in background")
		}
		return l.T("Pull if missing")
	}
	panic(fmt.Sprintf("unclassified image pull policy %v", p))
}

// PodmanValue is Podman's spelling of an already-resolved policy.
func (p ImagePullPolicy) PodmanValue() string {
	switch p {
	case ImagePullPolicyAlways:
		return "always"
	case ImagePullPolicyNewer:
		return "newer"
	case ImagePullPolicyMissing:
		return "missing"
	case ImagePullPolicyNever:
		return "never"
	case ImagePullPolicyAuto:
		panic("auto pull policy must resolve")
	}
	panic(fmt.Sprintf("unclassified image pull policy %v", p))
}

// ImageHostKind names an ImageHost variant.
type ImageHostKind string

const (
	ImageHostLocalPodman    ImageHostKind = "LocalPodman"
	ImageHostLocalDocker    ImageHostKind = "LocalDocker"
	ImageHostAppleContainer ImageHostKind = "AppleContainer"
	// The SSH kinds carry SSH.
	ImageHostSshPodman         ImageHostKind = "SshPodman"
	ImageHostSshDocker         ImageHostKind = "SshDocker"
	ImageHostSshAppleContainer ImageHostKind = "SshAppleContainer"
	// ImageHostSshNitro is the `mj-worker microvm` engine on an EC2 host;
	// see MicrovmEngine.
	ImageHostSshNitro ImageHostKind = "SshNitro"
)

// ImageHost is where a background image refresh runs.
//
// The SSH form wraps commands the way provisioning does rather than the way
// the preflight probes do: a pull runs for minutes, and the probes'
// two-second keepalive would drop the connection underneath it.
type ImageHost struct {
	Kind ImageHostKind
	SSH  *SshTarget
}

// MicrovmEngine is the name of the Nitro Sandbox host engine,
// `mj-worker microvm`. It implements the subset of Podman's verbs, flags and
// output formats that Mjolnir drives over SSH, so most call sites treat it
// like `podman`.
const MicrovmEngine = "microvm"

// NitroEnclavesSysfs is the Nitro Enclaves driver's sysfs directory. Its
// mem_pool/total and mem_pool/free hold the sandbox memory pool in decimal
// bytes, readable by every user (mode 0444); the engine admits launches
// against them and the capacity probe reports them.
const NitroEnclavesSysfs = "/sys/class/misc/nitro_enclaves"

// MicrovmEngineWorker is where the host engine's worker binary lives on an
// SSH host, relative to the login home. The daemon installs it there before
// the first engine call (see the controller's `ensure_microvm_engine`); this
// is the only place that names the path.
const MicrovmEngineWorker = ".local/share/hel/microvm/hel"

// EngineArgv is the argument vector that runs engine on its host, up to the
// verb.
//
// Podman, Docker and Apple's `container` are one program. The microVM engine
// is the installed worker run as root. `sudo` needs an absolute path and ssh
// quotes every argument, so the login shell cannot expand `$HOME`; the inner
// `sh` does it before `sudo` starts. Everything after this prefix reaches the
// engine unchanged, including stdin, stdout and the exit status.
func EngineArgv(engine string) []string {
	return EngineArgvWithEnv(engine, nil)
}

// EngineArgvWithEnv is EngineArgv for a command whose engine must inherit
// the environment variables names from the ssh command's environment. `sudo`
// resets the environment, so the microVM engine's prefix preserves exactly
// these; a value on the command line would be logged by `sudo` and visible
// in `ps`. Other engines inherit the whole environment and ignore names.
func EngineArgvWithEnv(engine string, names []string) []string {
	if engine == MicrovmEngine {
		return []string{"sh", "-c", fmt.Sprintf(`exec %s "$@"`, EngineShellWordsWithEnv(engine, names)), "mj-microvm"}
	}
	return []string{engine}
}

// EngineShellWords is engine as the words of a shell command line, for a
// script that runs it: `exec $(engine_shell_words) volume rm "$volume"`. The
// words contain `$HOME` for the microVM engine, so they belong inside a
// script that does not quote them away, never in an argument that ssh
// quotes.
func EngineShellWords(engine string) string {
	return EngineShellWordsWithEnv(engine, nil)
}

// EngineShellWordsWithEnv is EngineShellWords preserving the environment
// variables names through `sudo`; see EngineArgvWithEnv.
func EngineShellWordsWithEnv(engine string, names []string) string {
	if engine != MicrovmEngine {
		return engine
	}
	preserve := ""
	if len(names) > 0 {
		preserve = "--preserve-env=" + strings.Join(names, ",") + " "
	}
	return fmt.Sprintf(`sudo -n %s"$HOME/%s" %s`, preserve, MicrovmEngineWorker, MicrovmEngine)
}

// WithEngineArgv is args with a leading engine name expanded to the command
// that runs it.
func WithEngineArgv(args []string) []string {
	if len(args) > 0 && args[0] == MicrovmEngine {
		return append(EngineArgv(MicrovmEngine), args[1:]...)
	}
	return args
}

// EngineCommand is engine followed by args, as one command.
func EngineCommand(engine string, args []string) CommandSpec {
	argv := append(EngineArgv(engine), args...)
	return NewCommandSpec(argv[0], argv[1:])
}

// SSHEngineCommand is engine followed by args, run on the SSH host.
func SSHEngineCommand(class SshTrafficClass, ssh *SshTarget, engine string, args []string) CommandSpec {
	return SSHCommandOwned(class, ssh, append(EngineArgv(engine), args...))
}

// Engine is the container engine program this host runs.
func (h *ImageHost) Engine() string {
	switch h.Kind {
	case ImageHostLocalPodman, ImageHostSshPodman:
		return "podman"
	case ImageHostLocalDocker, ImageHostSshDocker:
		return "docker"
	case ImageHostAppleContainer, ImageHostSshAppleContainer:
		return "container"
	default:
		return MicrovmEngine
	}
}

// Label is how this host is named in a log line.
func (h *ImageHost) Label() string { //l10n:ignore names a container engine in logs, errors and cache keys
	switch h.Kind {
	case ImageHostLocalPodman:
		return "local podman"
	case ImageHostLocalDocker:
		return "local docker"
	case ImageHostAppleContainer:
		return "apple container"
	case ImageHostSshPodman:
		return "podman on " + h.SSH.Destination
	case ImageHostSshDocker:
		return "docker on " + h.SSH.Destination
	case ImageHostSshAppleContainer:
		return "apple container on " + h.SSH.Destination
	default:
		return "nitro sandboxes on " + h.SSH.Destination
	}
}

// Command runs args (an engine command line, starting with the engine's
// name) on this host.
func (h *ImageHost) Command(args []string, purpose string) CommandSpec {
	var command CommandSpec
	switch h.Kind {
	case ImageHostLocalPodman, ImageHostLocalDocker, ImageHostAppleContainer:
		command = NewCommandSpec(args[0], args[1:])
	default:
		argv := append(EngineArgv(args[0]), args[1:]...)
		command = SSHCommandOwned(SshTrafficClassControl, h.SSH, argv)
	}
	return command.WithPurpose(purpose)
}

// RefreshWhen is when a background refresh downloads an image.
//
// A host that already has the image is the common case, and most targets
// only need the copy to exist. Ordering matters: merging two targets that
// share an image takes the larger value, so one demanding target upgrades
// the pair.
type RefreshWhen int

const (
	// RefreshWhenWhenAbsent pulls only when the host has no copy (missing,
	// or auto on a fixed tag).
	RefreshWhenWhenAbsent RefreshWhen = iota
	// RefreshWhenAlways pulls every tick (always, or newer / auto on a
	// moving tag).
	RefreshWhenAlways
)

// ImageRefresh is the commands that keep one host's copy of one image
// current, away from any session launch. They run in this order, and only
// for that host.
type ImageRefresh struct {
	Host     ImageHost
	Image    string
	Platform *string
	// When says whether this image is downloaded only when the host lacks
	// it, or on every refresh.
	When RefreshWhen
	// ImageID reads the cached image id, so a pull that changed nothing
	// stays quiet. Run before and after the pull.
	ImageID CommandSpec
	Pull    CommandSpec
	// Prune removes dangling images and orphaned content only. Keep tagged
	// images ready for future sessions; `--all` would delete those preloaded
	// images.
	Prune CommandSpec
}

// ImageRefreshFor is the background refresh for one configured container
// target, or false when the target asked never to download the image in the
// background (Rust: image_refresh; renamed because the type ImageRefresh
// takes the name).
//
// `never` is the only opt-out. Every other policy at least wants the host to
// have a copy, so the daemon downloads a missing image once; `always` and
// `newer` keep the hourly pull they always had.
func ImageRefreshFor(host ImageHost, image string, platform *string, pullPolicy ImagePullPolicy) (ImageRefresh, bool) {
	var when RefreshWhen
	switch pullPolicy.Resolve(image) {
	case ImagePullPolicyAlways, ImagePullPolicyNewer:
		when = RefreshWhenAlways
	case ImagePullPolicyMissing:
		when = RefreshWhenWhenAbsent
	case ImagePullPolicyNever:
		return ImageRefresh{}, false
	default:
		panic("auto pull policy must resolve")
	}
	engine := host.Engine()
	// Apple's `container` CLI has no `--format` on `image inspect`: the exit
	// status is what says the image is present, and the printed description
	// stands in for the id when comparing before and after a pull.
	apple := host.Kind == ImageHostAppleContainer || host.Kind == ImageHostSshAppleContainer
	imageIDArgs := []string{engine, "image", "inspect"}
	if !apple {
		imageIDArgs = append(imageIDArgs, "--format", "{{.Id}}")
	}
	imageIDArgs = append(imageIDArgs, image)
	imageID := host.Command(imageIDArgs, "read the cached id of container image "+image)
	pullArgs := []string{engine}
	if apple {
		pullArgs = append(pullArgs, "image")
	}
	pullArgs = append(pullArgs, "pull")
	// Apple's engine runs only native images, so it takes no platform.
	if platform != nil && !apple {
		pullArgs = append(pullArgs, "--platform="+*platform)
	}
	pullArgs = append(pullArgs, image)
	pull := host.Command(pullArgs, "refresh container image "+image)
	pruneArgs := []string{engine, "image", "prune"}
	// Apple prunes without prompting and does not accept Docker/Podman's -f.
	if !apple {
		pruneArgs = append(pruneArgs, "-f")
	}
	prune := host.Command(pruneArgs, "remove dangling container images")
	var ownPlatform *string
	if platform != nil {
		copied := *platform
		ownPlatform = &copied
	}
	return ImageRefresh{
		Host:     host,
		Image:    image,
		Platform: ownPlatform,
		When:     when,
		ImageID:  imageID,
		Pull:     pull,
		Prune:    prune,
	}, true
}

func imageIsDigestPinned(image string) bool {
	i := strings.LastIndexByte(image, '@')
	return i >= 0 && i+1 < len(image)
}

func imageIsRemote(image string) bool {
	return !strings.HasPrefix(image, "localhost/") && !strings.HasPrefix(image, "local/")
}

func imageUsesLatestTag(image string) bool {
	name, _, _ := strings.Cut(image, "@")
	finalComponent := name
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		finalComponent = name[i+1:]
	}
	return !strings.Contains(finalComponent, ":") || strings.HasSuffix(finalComponent, ":latest")
}

// SshTarget is one `ssh` destination with the arguments that reach it.
type SshTarget struct {
	Destination string   `json:"destination"`
	SSHArgs     []string `json:"ssh_args"`
	// Os is the host's operating system. Only a bare runtime reaches a
	// `Windows` host; every generic SSH command builder refuses one.
	Os SshHostOs `json:"os,omitempty"`
}

// MarshalJSON writes SSHArgs as [] when empty, as serde does.
func (t SshTarget) MarshalJSON() ([]byte, error) {
	type plain SshTarget
	if t.SSHArgs == nil {
		t.SSHArgs = []string{}
	}
	return json.Marshal(plain(t))
}

// hostOS is the host's operating system; a missing target is a POSIX one.
func (t *SshTarget) hostOS() SshHostOs {
	if t == nil {
		return SshHostOsPosix
	}
	return t.Os
}

// Clone copies the target, including its argument slice.
func (t *SshTarget) Clone() SshTarget {
	return SshTarget{Destination: t.Destination, SSHArgs: append([]string{}, t.SSHArgs...), Os: t.Os}
}

// TargetsTargetTemplateKind names a TargetsTargetTemplate variant (serde tag
// "kind", snake_case).
type TargetsTargetTemplateKind string

const (
	TargetsTargetTemplateLocalBare TargetsTargetTemplateKind = "local_bare"
	// The local container kinds carry Container, serialized flattened
	// beside the tag.
	TargetsTargetTemplateLocalPodman    TargetsTargetTemplateKind = "local_podman"
	TargetsTargetTemplateLocalDocker    TargetsTargetTemplateKind = "local_docker"
	TargetsTargetTemplateAppleContainer TargetsTargetTemplateKind = "apple_container"
	// TargetsTargetTemplateSshBare carries SSH and WorkspacePrefix.
	TargetsTargetTemplateSshBare TargetsTargetTemplateKind = "ssh_bare"
	// The SSH container kinds carry SSH and Container.
	TargetsTargetTemplateSshPodman         TargetsTargetTemplateKind = "ssh_podman"
	TargetsTargetTemplateSshDocker         TargetsTargetTemplateKind = "ssh_docker"
	TargetsTargetTemplateSshAppleContainer TargetsTargetTemplateKind = "ssh_apple_container"
	TargetsTargetTemplateSshNitro          TargetsTargetTemplateKind = "ssh_nitro"
)

// TargetsTargetTemplate is a target as an execution plan needs it (Rust:
// targets::TargetTemplate). One struct with a kind field; the fields a kind
// does not carry are zero.
type TargetsTargetTemplate struct {
	Kind            TargetsTargetTemplateKind
	Container       *TargetsContainerTemplate
	SSH             *SshTarget
	WorkspacePrefix string
}

// MarshalJSON writes serde's internally tagged form.
func (t TargetsTargetTemplate) MarshalJSON() ([]byte, error) {
	var object serdeObject
	object.field("kind", t.Kind)
	switch t.Kind {
	case TargetsTargetTemplateLocalBare:
	case TargetsTargetTemplateLocalPodman, TargetsTargetTemplateLocalDocker, TargetsTargetTemplateAppleContainer:
		object.flatten(targetsContainerOrZero(t.Container))
	case TargetsTargetTemplateSshBare:
		object.field("ssh", targetsSSHOrZero(t.SSH))
		object.field("workspace_prefix", t.WorkspacePrefix)
	case TargetsTargetTemplateSshPodman, TargetsTargetTemplateSshDocker,
		TargetsTargetTemplateSshAppleContainer, TargetsTargetTemplateSshNitro:
		object.field("ssh", targetsSSHOrZero(t.SSH))
		object.field("container", targetsContainerOrZero(t.Container))
	default:
		return nil, fmt.Errorf("unknown target template kind %q", t.Kind)
	}
	return object.finish()
}

func targetsSSHOrZero(ssh *SshTarget) SshTarget {
	if ssh == nil {
		return SshTarget{}
	}
	return *ssh
}

func targetsContainerOrZero(container *TargetsContainerTemplate) TargetsContainerTemplate {
	if container == nil {
		return TargetsContainerTemplate{PullPolicy: ImagePullPolicyAuto}
	}
	return *container
}

// UnmarshalJSON reads serde's internally tagged form; a missing
// workspace_prefix of ssh_bare defaults to defaultSSHPrefix().
func (t *TargetsTargetTemplate) UnmarshalJSON(data []byte) error {
	kind, err := serdeTag(data, "kind")
	if err != nil {
		return err
	}
	decodeContainer := func(raw []byte) (*TargetsContainerTemplate, error) {
		if err := requireFields(raw, "image"); err != nil {
			return nil, err
		}
		var container TargetsContainerTemplate
		if err := json.Unmarshal(raw, &container); err != nil {
			return nil, err
		}
		return &container, nil
	}
	decodeSSH := func(raw []byte) (*SshTarget, error) {
		var ssh SshTarget
		if err := json.Unmarshal(raw, &ssh); err != nil {
			return nil, err
		}
		return &ssh, nil
	}
	switch TargetsTargetTemplateKind(kind) {
	case TargetsTargetTemplateLocalBare:
		*t = TargetsTargetTemplate{Kind: TargetsTargetTemplateLocalBare}
	case TargetsTargetTemplateLocalPodman, TargetsTargetTemplateLocalDocker, TargetsTargetTemplateAppleContainer:
		container, err := decodeContainer(data)
		if err != nil {
			return err
		}
		*t = TargetsTargetTemplate{Kind: TargetsTargetTemplateKind(kind), Container: container}
	case TargetsTargetTemplateSshBare:
		var wire struct {
			SSH             json.RawMessage `json:"ssh"`
			WorkspacePrefix *string         `json:"workspace_prefix"`
		}
		if err := requireFields(data, "ssh"); err != nil {
			return err
		}
		if err := json.Unmarshal(data, &wire); err != nil {
			return err
		}
		ssh, err := decodeSSH(wire.SSH)
		if err != nil {
			return err
		}
		prefix := defaultSSHPrefix()
		if wire.WorkspacePrefix != nil {
			prefix = *wire.WorkspacePrefix
		}
		*t = TargetsTargetTemplate{Kind: TargetsTargetTemplateSshBare, SSH: ssh, WorkspacePrefix: prefix}
	case TargetsTargetTemplateSshPodman, TargetsTargetTemplateSshDocker,
		TargetsTargetTemplateSshAppleContainer, TargetsTargetTemplateSshNitro:
		var wire struct {
			SSH       json.RawMessage `json:"ssh"`
			Container json.RawMessage `json:"container"`
		}
		if err := requireFields(data, "ssh", "container"); err != nil {
			return err
		}
		if err := json.Unmarshal(data, &wire); err != nil {
			return err
		}
		ssh, err := decodeSSH(wire.SSH)
		if err != nil {
			return err
		}
		container, err := decodeContainer(wire.Container)
		if err != nil {
			return err
		}
		*t = TargetsTargetTemplate{Kind: TargetsTargetTemplateKind(kind), SSH: ssh, Container: container}
	default:
		return serdeUnknownVariant(kind, "local_bare", "local_podman", "local_docker", "apple_container",
			"ssh_bare", "ssh_podman", "ssh_docker", "ssh_apple_container", "ssh_nitro")
	}
	return nil
}

// UnmarshalJSON requires `destination`, as serde does.
func (t *SshTarget) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "destination"); err != nil {
		return err
	}
	type plain SshTarget
	var value plain
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*t = SshTarget(value)
	return nil
}

func defaultSSHPrefix() string {
	return ".local/share/hel/workspaces"
}

// TargetsPodmanWorkspaceLocatorKind names a TargetsPodmanWorkspaceLocator
// variant (serde tag "kind", snake_case).
type TargetsPodmanWorkspaceLocatorKind string

const (
	// TargetsPodmanWorkspaceLocatorContainerLayer is the default; the empty
	// kind means it too.
	TargetsPodmanWorkspaceLocatorContainerLayer TargetsPodmanWorkspaceLocatorKind = "container_layer"
	// TargetsPodmanWorkspaceLocatorVolume carries Name.
	TargetsPodmanWorkspaceLocatorVolume TargetsPodmanWorkspaceLocatorKind = "volume"
	// TargetsPodmanWorkspaceLocatorHostPath carries Path, Helper and
	// Resource.
	TargetsPodmanWorkspaceLocatorHostPath TargetsPodmanWorkspaceLocatorKind = "host_path"
)

// TargetsPodmanWorkspaceLocator is where one Podman session's workspace
// lives (Rust: targets::PodmanWorkspaceLocator). The zero value is the Rust
// default, container_layer.
type TargetsPodmanWorkspaceLocator struct {
	Kind     TargetsPodmanWorkspaceLocatorKind
	Name     string
	Path     string
	Helper   []string
	Resource string
}

// EffectiveKind is Kind with the zero value read as container_layer.
func (l TargetsPodmanWorkspaceLocator) EffectiveKind() TargetsPodmanWorkspaceLocatorKind {
	if l.Kind == "" {
		return TargetsPodmanWorkspaceLocatorContainerLayer
	}
	return l.Kind
}

// Equal is Rust's derived PartialEq: the zero kind equals container_layer,
// only the variant's own fields count, and a helper compares by contents.
func (l TargetsPodmanWorkspaceLocator) Equal(other TargetsPodmanWorkspaceLocator) bool {
	kind := l.EffectiveKind()
	if kind != other.EffectiveKind() {
		return false
	}
	switch kind {
	case TargetsPodmanWorkspaceLocatorVolume:
		return l.Name == other.Name
	case TargetsPodmanWorkspaceLocatorHostPath:
		return l.Path == other.Path && slices.Equal(l.Helper, other.Helper) && l.Resource == other.Resource
	default:
		return true
	}
}

// MarshalJSON writes serde's internally tagged form.
func (l TargetsPodmanWorkspaceLocator) MarshalJSON() ([]byte, error) {
	kind := l.EffectiveKind()
	switch kind {
	case TargetsPodmanWorkspaceLocatorVolume:
		return json.Marshal(struct {
			Kind TargetsPodmanWorkspaceLocatorKind `json:"kind"`
			Name string                            `json:"name"`
		}{kind, l.Name})
	case TargetsPodmanWorkspaceLocatorHostPath:
		helper := l.Helper
		if helper == nil {
			helper = []string{}
		}
		return json.Marshal(struct {
			Kind     TargetsPodmanWorkspaceLocatorKind `json:"kind"`
			Path     string                            `json:"path"`
			Helper   []string                          `json:"helper"`
			Resource string                            `json:"resource"`
		}{kind, l.Path, helper, l.Resource})
	default:
		return json.Marshal(struct {
			Kind TargetsPodmanWorkspaceLocatorKind `json:"kind"`
		}{kind})
	}
}

// UnmarshalJSON reads serde's internally tagged form.
func (l *TargetsPodmanWorkspaceLocator) UnmarshalJSON(data []byte) error {
	kind, err := serdeTag(data, "kind")
	if err != nil {
		return err
	}
	switch TargetsPodmanWorkspaceLocatorKind(kind) {
	case TargetsPodmanWorkspaceLocatorContainerLayer:
		*l = TargetsPodmanWorkspaceLocator{Kind: TargetsPodmanWorkspaceLocatorContainerLayer}
	case TargetsPodmanWorkspaceLocatorVolume:
		if err := requireFields(data, "name"); err != nil {
			return err
		}
		var wire struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(data, &wire); err != nil {
			return err
		}
		*l = TargetsPodmanWorkspaceLocator{Kind: TargetsPodmanWorkspaceLocatorVolume, Name: wire.Name}
	case TargetsPodmanWorkspaceLocatorHostPath:
		if err := requireFields(data, "path", "helper", "resource"); err != nil {
			return err
		}
		var wire struct {
			Path     string   `json:"path"`
			Helper   []string `json:"helper"`
			Resource string   `json:"resource"`
		}
		if err := json.Unmarshal(data, &wire); err != nil {
			return err
		}
		*l = TargetsPodmanWorkspaceLocator{Kind: TargetsPodmanWorkspaceLocatorHostPath, Path: wire.Path, Helper: wire.Helper, Resource: wire.Resource}
	default:
		return serdeUnknownVariant(kind, "container_layer", "volume", "host_path")
	}
	return nil
}

// TargetsTargetLocatorKind names a TargetsTargetLocator variant (serde tag
// "kind", snake_case).
type TargetsTargetLocatorKind string

const (
	// TargetsTargetLocatorLocalBare carries WorkerRoot.
	TargetsTargetLocatorLocalBare TargetsTargetLocatorKind = "local_bare"
	// TargetsTargetLocatorLocalPodman carries ContainerID, WorkspaceStorage
	// and BorrowedFrom.
	TargetsTargetLocatorLocalPodman TargetsTargetLocatorKind = "local_podman"
	// TargetsTargetLocatorLocalDocker and AppleContainer carry ContainerID
	// and BorrowedFrom.
	TargetsTargetLocatorLocalDocker    TargetsTargetLocatorKind = "local_docker"
	TargetsTargetLocatorAppleContainer TargetsTargetLocatorKind = "apple_container"
	// TargetsTargetLocatorAwsEc2 carries Profile, Region, InstanceID, SSH and
	// Workspace.
	TargetsTargetLocatorAwsEc2 TargetsTargetLocatorKind = "aws_ec2"
	// TargetsTargetLocatorSshHostBare carries SSH and DataRoot.
	TargetsTargetLocatorSshHostBare TargetsTargetLocatorKind = "ssh_host_bare"
	// TargetsTargetLocatorSshBare carries SSH, Workspace and WorkerID.
	TargetsTargetLocatorSshBare TargetsTargetLocatorKind = "ssh_bare"
	// TargetsTargetLocatorSshPodman carries SSH, ContainerID,
	// WorkspaceStorage and BorrowedFrom.
	TargetsTargetLocatorSshPodman TargetsTargetLocatorKind = "ssh_podman"
	// The other SSH container kinds carry SSH, ContainerID and BorrowedFrom.
	TargetsTargetLocatorSshDocker         TargetsTargetLocatorKind = "ssh_docker"
	TargetsTargetLocatorSshAppleContainer TargetsTargetLocatorKind = "ssh_apple_container"
	TargetsTargetLocatorSshNitro          TargetsTargetLocatorKind = "ssh_nitro"
)

// TargetsTargetLocator is a provisioned target as an execution plan needs it
// (Rust: targets::TargetLocator). One struct with a kind field; the fields a
// kind does not carry are zero.
type TargetsTargetLocator struct {
	Kind       TargetsTargetLocatorKind
	WorkerRoot string
	// ContainerID names the container or sandbox.
	ContainerID      string
	WorkspaceStorage TargetsPodmanWorkspaceLocator
	// BorrowedFrom is the session that owns the container when this locator
	// is a sub-agent child borrowing its parent's container; nil when the
	// session owns the container itself.
	BorrowedFrom *string
	Profile      string
	Region       string
	InstanceID   string
	SSH          *SshTarget
	Workspace    string
	// WorkerID: a borrowed-target child has its own worker identity in the
	// parent's workspace.
	WorkerID *string
	// DataRoot is the root of an SSH host's data layout (SshHostBare).
	DataRoot string
}

// MarshalJSON writes serde's internally tagged form, with each kind's fields
// in declaration order.
func (l TargetsTargetLocator) MarshalJSON() ([]byte, error) {
	var object serdeObject
	object.field("kind", l.Kind)
	switch l.Kind {
	case TargetsTargetLocatorLocalBare:
		object.field("worker_root", l.WorkerRoot)
	case TargetsTargetLocatorLocalPodman:
		object.field("container_id", l.ContainerID)
		object.field("workspace_storage", l.WorkspaceStorage)
		object.fieldUnless(l.BorrowedFrom == nil, "borrowed_from", l.BorrowedFrom)
	case TargetsTargetLocatorLocalDocker, TargetsTargetLocatorAppleContainer:
		object.field("container_id", l.ContainerID)
		object.fieldUnless(l.BorrowedFrom == nil, "borrowed_from", l.BorrowedFrom)
	case TargetsTargetLocatorAwsEc2:
		object.field("profile", l.Profile)
		object.field("region", l.Region)
		object.field("instance_id", l.InstanceID)
		object.field("ssh", targetsSSHOrZero(l.SSH))
		object.field("workspace", l.Workspace)
	case TargetsTargetLocatorSshHostBare:
		object.field("ssh", targetsSSHOrZero(l.SSH))
		object.field("data_root", l.DataRoot)
	case TargetsTargetLocatorSshBare:
		object.field("ssh", targetsSSHOrZero(l.SSH))
		object.field("workspace", l.Workspace)
		object.fieldUnless(l.WorkerID == nil, "worker_id", l.WorkerID)
	case TargetsTargetLocatorSshPodman:
		object.field("ssh", targetsSSHOrZero(l.SSH))
		object.field("container_id", l.ContainerID)
		object.field("workspace_storage", l.WorkspaceStorage)
		object.fieldUnless(l.BorrowedFrom == nil, "borrowed_from", l.BorrowedFrom)
	case TargetsTargetLocatorSshDocker, TargetsTargetLocatorSshAppleContainer, TargetsTargetLocatorSshNitro:
		object.field("ssh", targetsSSHOrZero(l.SSH))
		object.field("container_id", l.ContainerID)
		object.fieldUnless(l.BorrowedFrom == nil, "borrowed_from", l.BorrowedFrom)
	default:
		return nil, fmt.Errorf("unknown target locator kind %q", l.Kind)
	}
	return object.finish()
}

// UnmarshalJSON reads serde's internally tagged form.
func (l *TargetsTargetLocator) UnmarshalJSON(data []byte) error {
	kind, err := serdeTag(data, "kind")
	if err != nil {
		return err
	}
	var required []string
	switch TargetsTargetLocatorKind(kind) {
	case TargetsTargetLocatorLocalBare:
		required = []string{"worker_root"}
	case TargetsTargetLocatorLocalPodman, TargetsTargetLocatorLocalDocker, TargetsTargetLocatorAppleContainer:
		required = []string{"container_id"}
	case TargetsTargetLocatorAwsEc2:
		required = []string{"profile", "region", "instance_id", "ssh", "workspace"}
	case TargetsTargetLocatorSshHostBare:
		required = []string{"ssh", "data_root"}
	case TargetsTargetLocatorSshBare:
		required = []string{"ssh", "workspace"}
	case TargetsTargetLocatorSshPodman, TargetsTargetLocatorSshDocker,
		TargetsTargetLocatorSshAppleContainer, TargetsTargetLocatorSshNitro:
		required = []string{"ssh", "container_id"}
	default:
		return serdeUnknownVariant(kind, "local_bare", "local_podman", "local_docker", "apple_container",
			"aws_ec2", "ssh_host_bare", "ssh_bare", "ssh_podman", "ssh_docker", "ssh_apple_container", "ssh_nitro")
	}
	if err := requireFields(data, required...); err != nil {
		return err
	}
	locator := TargetsTargetLocator{Kind: TargetsTargetLocatorKind(kind)}
	// Only the fields of this kind are read; serde ignores the others.
	var fields map[string]any
	switch locator.Kind {
	case TargetsTargetLocatorLocalBare:
		fields = map[string]any{"worker_root": &locator.WorkerRoot}
	case TargetsTargetLocatorLocalPodman:
		fields = map[string]any{"container_id": &locator.ContainerID, "workspace_storage": &locator.WorkspaceStorage, "borrowed_from": &locator.BorrowedFrom}
	case TargetsTargetLocatorLocalDocker, TargetsTargetLocatorAppleContainer:
		fields = map[string]any{"container_id": &locator.ContainerID, "borrowed_from": &locator.BorrowedFrom}
	case TargetsTargetLocatorAwsEc2:
		fields = map[string]any{"profile": &locator.Profile, "region": &locator.Region, "instance_id": &locator.InstanceID, "ssh": &locator.SSH, "workspace": &locator.Workspace}
	case TargetsTargetLocatorSshHostBare:
		fields = map[string]any{"ssh": &locator.SSH, "data_root": &locator.DataRoot}
	case TargetsTargetLocatorSshBare:
		fields = map[string]any{"ssh": &locator.SSH, "workspace": &locator.Workspace, "worker_id": &locator.WorkerID}
	case TargetsTargetLocatorSshPodman:
		fields = map[string]any{"ssh": &locator.SSH, "container_id": &locator.ContainerID, "workspace_storage": &locator.WorkspaceStorage, "borrowed_from": &locator.BorrowedFrom}
	default:
		fields = map[string]any{"ssh": &locator.SSH, "container_id": &locator.ContainerID, "borrowed_from": &locator.BorrowedFrom}
	}
	raw, err := decodeObject(data)
	if err != nil {
		return err
	}
	for name, target := range fields {
		if value, ok := raw[name]; ok {
			if err := json.Unmarshal(value, target); err != nil {
				return err
			}
		}
	}
	*l = locator
	return nil
}

// ContainerEngine is the engine this template's target runs, when it runs
// one.
func (t *TargetsTargetTemplate) ContainerEngine() (string, bool) {
	switch t.Kind {
	case TargetsTargetTemplateLocalPodman, TargetsTargetTemplateSshPodman:
		return "podman", true
	case TargetsTargetTemplateLocalDocker, TargetsTargetTemplateSshDocker:
		return "docker", true
	case TargetsTargetTemplateAppleContainer, TargetsTargetTemplateSshAppleContainer:
		return "container", true
	case TargetsTargetTemplateSshNitro:
		return MicrovmEngine, true
	default:
		return "", false
	}
}

// ImageHost is the host that downloads this target's image, with the
// container settings that name the image. false for targets that run no
// image.
func (t *TargetsTargetTemplate) ImageHost() (ImageHost, *TargetsContainerTemplate, bool) {
	var kind ImageHostKind
	switch t.Kind {
	case TargetsTargetTemplateLocalPodman:
		kind = ImageHostLocalPodman
	case TargetsTargetTemplateLocalDocker:
		kind = ImageHostLocalDocker
	case TargetsTargetTemplateAppleContainer:
		kind = ImageHostAppleContainer
	case TargetsTargetTemplateSshPodman:
		kind = ImageHostSshPodman
	case TargetsTargetTemplateSshDocker:
		kind = ImageHostSshDocker
	case TargetsTargetTemplateSshAppleContainer:
		kind = ImageHostSshAppleContainer
	case TargetsTargetTemplateSshNitro:
		kind = ImageHostSshNitro
	default:
		return ImageHost{}, nil, false
	}
	host := ImageHost{Kind: kind}
	if t.SSH != nil && strings.HasPrefix(string(kind), "Ssh") {
		ssh := t.SSH.Clone()
		host.SSH = &ssh
	}
	return host, t.Container, true
}

// Equal is Rust's derived PartialEq on targets::TargetLocator: the same
// variant with equal fields. Only the fields the kind carries count (those
// MarshalJSON writes), the workspace storage compares as its Rust value, a
// missing SSH target is the zero one, and argument lists compare by
// contents. A locator of no known kind has no Rust value and equals nothing.
func (l TargetsTargetLocator) Equal(other TargetsTargetLocator) bool {
	if l.Kind != other.Kind {
		return false
	}
	ssh := func() bool {
		left, right := targetsSSHOrZero(l.SSH), targetsSSHOrZero(other.SSH)
		return left.Destination == right.Destination && slices.Equal(left.SSHArgs, right.SSHArgs)
	}
	container := func() bool {
		return l.ContainerID == other.ContainerID && configOptionalEqual(l.BorrowedFrom, other.BorrowedFrom)
	}
	switch l.Kind {
	case TargetsTargetLocatorLocalBare:
		return l.WorkerRoot == other.WorkerRoot
	case TargetsTargetLocatorLocalPodman:
		return container() && l.WorkspaceStorage.Equal(other.WorkspaceStorage)
	case TargetsTargetLocatorLocalDocker, TargetsTargetLocatorAppleContainer:
		return container()
	case TargetsTargetLocatorAwsEc2:
		return l.Profile == other.Profile && l.Region == other.Region && l.InstanceID == other.InstanceID &&
			ssh() && l.Workspace == other.Workspace
	case TargetsTargetLocatorSshHostBare:
		return ssh() && statePathEqual(l.DataRoot, other.DataRoot)
	case TargetsTargetLocatorSshBare:
		return ssh() && l.Workspace == other.Workspace && configOptionalEqual(l.WorkerID, other.WorkerID)
	case TargetsTargetLocatorSshPodman:
		return ssh() && container() && l.WorkspaceStorage.Equal(other.WorkspaceStorage)
	case TargetsTargetLocatorSshDocker, TargetsTargetLocatorSshAppleContainer, TargetsTargetLocatorSshNitro:
		return ssh() && container()
	default:
		return false
	}
}

// ContainerEndpoint is the engine and host holding a container, borrowed
// from its locator.
type ContainerEndpoint struct {
	Engine string
	// SSH is the host the engine runs on; nil for this host.
	SSH         *SshTarget
	ContainerID string
}

// HostCommand runs a command on the engine's host.
func (e ContainerEndpoint) HostCommand(class SshTrafficClass, command CommandSpec) CommandSpec {
	if e.SSH != nil {
		return CommandOverSSH(class, command, e.SSH)
	}
	return command
}

// CommandOverSSH moves a command to the remote host without losing its
// input or lifecycle metadata.
func CommandOverSSH(class SshTrafficClass, command CommandSpec, ssh *SshTarget) CommandSpec {
	remote := append([]string{command.Program}, command.Args...)
	wrapped := SSHCommandOwned(class, ssh, remote)
	command.Program = wrapped.Program
	command.Args = wrapped.Args
	// The remote host runs the command line, not this computer's form of it.
	command.windowsHost = nil
	// The wrapped command now opens an SSH session, so it is admitted and
	// placed on a shared connection like any other.
	command.SSHDestination = wrapped.SSHDestination
	command.SSHSession = wrapped.SSHSession
	return command
}

// HostOS is the operating system of the host this locator's worker runs on
// (sessionHostOS): this machine's for a local bare session, the configured
// one for a bare SSH session.
func (l *TargetsTargetLocator) HostOS() SshHostOs {
	switch l.Kind {
	case TargetsTargetLocatorLocalBare:
		return sessionHostOS(sessionHostThisMachine, SshHostOsPosix)
	case TargetsTargetLocatorSshBare:
		return sessionHostOS(sessionHostSSHMachine, l.SSH.hostOS())
	default:
		return sessionHostOS(sessionHostPOSIX, SshHostOsPosix)
	}
}

// ContainerEndpoint is the container this locator names and where its
// engine runs; false for a target without one.
func (l *TargetsTargetLocator) ContainerEndpoint() (ContainerEndpoint, bool) {
	var ssh *SshTarget
	switch l.Kind {
	case TargetsTargetLocatorLocalPodman, TargetsTargetLocatorLocalDocker, TargetsTargetLocatorAppleContainer:
	case TargetsTargetLocatorSshPodman, TargetsTargetLocatorSshDocker, TargetsTargetLocatorSshAppleContainer,
		TargetsTargetLocatorSshNitro:
		ssh = l.SSH
	default:
		return ContainerEndpoint{}, false
	}
	engine, ok := l.ContainerEngine()
	if !ok {
		panic("container locator")
	}
	return ContainerEndpoint{Engine: engine, SSH: ssh, ContainerID: l.ContainerID}, true
}

// CPUAccounting: container placement includes borrowed workers: each can
// survive its owner moving.
func (l *TargetsTargetLocator) CPUAccounting() CpuAccountingMode {
	if _, ok := l.ContainerEngine(); ok {
		return CpuAccountingModeContainer
	}
	return CpuAccountingModeProcessTree
}

// KindName is the target kind spelling shared with the configured
// TargetTemplate.
func (l *TargetsTargetLocator) KindName() string {
	return strings.ReplaceAll(string(l.Kind), "_", "-")
}

// ContainerEngine is the engine this locator's target runs, when it runs
// one.
func (l *TargetsTargetLocator) ContainerEngine() (string, bool) {
	switch l.Kind {
	case TargetsTargetLocatorLocalPodman, TargetsTargetLocatorSshPodman:
		return "podman", true
	case TargetsTargetLocatorLocalDocker, TargetsTargetLocatorSshDocker:
		return "docker", true
	case TargetsTargetLocatorAppleContainer, TargetsTargetLocatorSshAppleContainer:
		return "container", true
	case TargetsTargetLocatorSshNitro:
		return MicrovmEngine, true
	default:
		return "", false
	}
}

// TargetRecoveryPlan describes the recorded target. Each recovery resolves
// it under the shared lock before building actions for the verified runtime ID.
//
// Exists lists containers directly for Podman and Docker. Only Nitro has
// a native exists command whose status 1 proves absence.
//
// ContainerKey uniquely identifies the container across every session sharing
// it (owner and borrowed sub-agents) so recovery transitions serialize on one
// decision point per container.
type TargetRecoveryPlan struct {
	Endpoint     ContainerEndpoint
	Exists       CommandSpec
	SessionID    string
	ContainerKey string
}

// TargetRecoveryOutcome is what recovering a target did.
type TargetRecoveryOutcome int

const (
	TargetRecoveryOutcomeNotRequired TargetRecoveryOutcome = iota
	TargetRecoveryOutcomeMissing
	TargetRecoveryOutcomeAlreadyRunning
	TargetRecoveryOutcomeStarted
)

// ResourceName is the container and volume name for a session.
func ResourceName(sessionID string) (string, error) {
	if err := ValidateSessionID(sessionID); err != nil {
		return "", err
	}
	var readable strings.Builder
	for _, character := range sessionID {
		if readable.Len() == 12 {
			break
		}
		if character < 0x80 && (unicode.IsLetter(character) || unicode.IsDigit(character)) {
			readable.WriteRune(unicode.ToLower(character))
		}
	}
	digest := sha256.Sum256([]byte(sessionID))
	return fmt.Sprintf("mj-%s-%02x%02x%02x", readable.String(), digest[0], digest[1], digest[2]), nil
}

// MoveResourceName: resource generations let a Move retain its source while
// provisioning the destination.
func MoveResourceName(sessionID, operationID string) (string, error) {
	digest := sha256.Sum256([]byte(operationID))
	base, err := ResourceName(sessionID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-move-%s", base, LowerHex(digest[:8])), nil
}

// ResourceNameBelongsTo reports whether name is the session's resource name
// or one of its Move generations.
func ResourceNameBelongsTo(name, sessionID string) (bool, error) {
	base, err := ResourceName(sessionID)
	if err != nil {
		return false, err
	}
	if name == base {
		return true, nil
	}
	suffix, ok := strings.CutPrefix(name, base+"-move-")
	if !ok || len(suffix) != 16 {
		return false, nil
	}
	for i := 0; i < len(suffix); i++ {
		b := suffix[i]
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F') {
			return false, nil
		}
	}
	return true, nil
}

// PodmanWorkspaceLocatorNamed is the workspace locator for the container
// resource name.
func PodmanWorkspaceLocatorNamed(template *TargetsContainerTemplate, name string) (TargetsPodmanWorkspaceLocator, error) {
	resource := name + "-workspace"
	storage := template.WorkspaceStorage
	switch storage.EffectiveKind() {
	case TargetsPodmanWorkspaceStoragePodmanVolume:
		return TargetsPodmanWorkspaceLocator{Kind: TargetsPodmanWorkspaceLocatorVolume, Name: resource}, nil
	case TargetsPodmanWorkspaceStorageHostHelper:
		if !IsAbsolute(storage.Root) {
			return TargetsPodmanWorkspaceLocator{}, errors.New("Podman workspace storage root must be absolute")
		}
		if len(storage.Helper) == 0 || slices.Contains(storage.Helper, "") {
			return TargetsPodmanWorkspaceLocator{}, errors.New("Podman workspace storage helper must contain non-empty arguments")
		}
		return TargetsPodmanWorkspaceLocator{
			Kind:     TargetsPodmanWorkspaceLocatorHostPath,
			Path:     Text(Join(storage.Root, resource)),
			Helper:   append([]string{}, storage.Helper...),
			Resource: resource,
		}, nil
	default:
		return TargetsPodmanWorkspaceLocator{Kind: TargetsPodmanWorkspaceLocatorContainerLayer}, nil
	}
}

// ContainerWorkspaceRoot is the in-container workspace root a session's
// repositories live under.
//
// recorded is the session record's `container_workspace`. A session whose
// container predates per-session workspaces has none and keeps the legacy
// shared `/workspace`; every session created since records
// `/workspace/<session id>`, so a build cache shared by every container on a
// host never sees two checkouts of one project at the same absolute path.
func ContainerWorkspaceRoot(recorded *string) string {
	if recorded == nil {
		return ContainerWorkspace
	}
	return Text(*recorded)
}

// NewContainerWorkspace is the per-session container workspace recorded for
// a session created now.
func NewContainerWorkspace(sessionID string) (string, error) {
	if err := ValidateSessionID(sessionID); err != nil {
		return "", err
	}
	return Join(ContainerWorkspace, sessionID), nil
}

// AWSWorkspace is the workspace directory an EC2 session owns in its login
// home.
//
// EC2 instances are provisioned per session, so the path is decided by the
// session id alone and is the same whether it is read from a target template
// or rebuilt from a stored locator.
func AWSWorkspace(sessionID string) string {
	return ".local/share/hel/workspaces/" + sessionID
}

// WorkspaceFor is the workspace an SSH bare session owns.
func WorkspaceFor(template *TargetsTargetTemplate, sessionID string) (string, error) {
	if err := ValidateSessionID(sessionID); err != nil {
		return "", err
	}
	switch template.Kind {
	case TargetsTargetTemplateLocalBare:
		return "", errors.New("local bare projects use their selected directory")
	case TargetsTargetTemplateSshBare:
		// Remote commands are single-quoted, so a literal tilde would name a
		// directory called "~". A relative path starts at the login home for
		// ssh and scp alike.
		hostOS := template.SSH.hostOS()
		prefix, ok := WorkspacePrefixForSSH(hostOS, template.WorkspacePrefix)
		if !ok {
			return "", fmt.Errorf("workspace_prefix %s must name a directory below the login's home, such as ~/workspaces, or an absolute path below the root, without ..",
				debugString(template.WorkspacePrefix))
		}
		return TextForSSH(hostOS, JoinForSSH(hostOS, prefix, sessionID)), nil
	default:
		// A container workspace is per session and recorded on the session
		// record, so it is read with ContainerWorkspaceRoot instead.
		return "", errors.New("container targets use the session's recorded container workspace")
	}
}

// CommandOnLocator wraps an argv vector for execution at a provisioned
// session target.
func CommandOnLocator(class SshTrafficClass, locator *TargetsTargetLocator, sessionID string, args []string, purpose string) (CommandSpec, error) {
	if err := VerifyLocator(locator, sessionID); err != nil {
		return CommandSpec{}, err
	}
	if len(args) == 0 {
		return CommandSpec{}, errors.New("target command must not be empty")
	}
	return LocatorCommand(class, locator, args).WithPurpose(purpose), nil
}

// LocatorCommand wraps a non-empty argv vector for execution at a target,
// without checking that the locator belongs to a particular session. Every
// per-target command is built here, so each target kind is spelled out once.
func LocatorCommand(class SshTrafficClass, locator *TargetsTargetLocator, args []string) CommandSpec {
	switch locator.Kind {
	case TargetsTargetLocatorLocalBare:
		if len(args) == 0 {
			panic("target command must not be empty")
		}
		return NewCommandSpec(args[0], args[1:])
	case TargetsTargetLocatorAwsEc2, TargetsTargetLocatorSshBare, TargetsTargetLocatorSshHostBare:
		return SSHCommandOwned(class, locator.SSH, args)
	default:
		endpoint, ok := locator.ContainerEndpoint()
		if !ok {
			panic("unknown target locator")
		}
		return endpoint.ExecCommand(class, args)
	}
}

// ExecCommand runs args inside this container, draining remote output on
// the engine host if the SSH client disconnects.
func (e ContainerEndpoint) ExecCommand(class SshTrafficClass, args []string) CommandSpec {
	if e.SSH == nil {
		return ContainerExec(e.Engine, e.ContainerID, args)
	}
	remote := DrainedContainerExec(e.Engine, e.ContainerID, args)
	argv := append([]string{remote.Program}, remote.Args...)
	return SSHCommandOwned(class, e.SSH, argv).InContainer()
}

// WindowsWorkerDataRoot is the home-relative root for Windows SSH workers.
func WindowsWorkerDataRoot() string { return `.local\share\hel` }

// WindowsWorkerStoreRoot is the home-relative worker store on Windows SSH.
func WindowsWorkerStoreRoot() string {
	return JoinForSSH(SshHostOsWindows, WindowsWorkerDataRoot(), "worker-binaries")
}

// WorkerRoot is the worker root of a session on its target.
func WorkerRoot(locator *TargetsTargetLocator, sessionID string) (string, error) {
	if err := VerifyLocator(locator, sessionID); err != nil {
		return "", err
	}
	switch locator.Kind {
	case TargetsTargetLocatorLocalBare:
		return locator.WorkerRoot, nil
	case TargetsTargetLocatorSshHostBare:
		return Text(DataLayoutAt(locator.DataRoot).WorkerRoot(sessionID)), nil
	case TargetsTargetLocatorAwsEc2:
		return ".local/share/hel/workers/" + sessionID, nil
	case TargetsTargetLocatorSshBare:
		worker := sessionID
		if locator.WorkerID != nil {
			worker = *locator.WorkerID
		}
		return SshBareWorkerRoot(locator.SSH.hostOS(), worker), nil
	default:
		return "/var/lib/hel/workers/" + sessionID, nil
	}
}

// SshBareWorkerRoot is the root of a bare worker on a host running os. The
// worker's ID alone names it, so it can be found without knowing the
// session's workspace. The caller has validated the ID.
func SshBareWorkerRoot(os SshHostOs, workerID string) string {
	switch os {
	case SshHostOsPosix:
		return ".local/share/hel/workers/" + workerID
	case SshHostOsWindows:
		return JoinForSSH(SshHostOsWindows, WindowsWorkerDataRoot(), `workers\`+workerID)
	}
	panic("unclassified SSH host os " + string(os))
}

// ContainerExec runs args in a container with stdin attached, as
// InContainerArgs starts them.
func ContainerExec(engine, containerID string, args []string) CommandSpec {
	return EngineCommand(engine, append([]string{"exec", "-i", containerID}, InContainerArgs(args)...)).InContainer()
}

// InContainerArgs is args, a command for a container's engine to exec, as
// every daemon command in a container starts. The engine does not pass the
// caller's environment on, so a shell in the container sees the image's ENV
// and the target's --env settings, which may set bash's options; a shell, or
// env (which may start one), starts without them, as WithoutBashOptions
// does. Its env is the one on the container's PATH, as InEnglish's is: an
// image need not have /usr/bin/env, and the image sets PATH. A program
// started directly is left alone, so the engine still reports a missing one
// as "not found", as launchfence expects.
func InContainerArgs(args []string) []string {
	if len(args) == 0 {
		return args
	}
	switch program := args[0]; program[strings.LastIndexByte(program, '/')+1:] {
	case "sh", "bash", "env":
		return withoutBashOptionsBy("env", args)
	}
	return args
}

// ContainerShellWords is shell as InContainerArgs starts it, as text for a
// host script that runs `engine exec <container> <words> -c …` itself.
func ContainerShellWords(shell string) string {
	return JoinRemoteCommand(InContainerArgs([]string{shell}))
}

// ContainerUpload copies source, a path of the engine's host, to destination in
// a container. The engine writes there with the container's files as its root, so
// its errors name the container's paths.
func ContainerUpload(engine, source, containerID, destination string) CommandSpec {
	return EngineCommand(engine, []string{"cp", source, containerID + ":" + destination}).IntoContainer()
}

// DrainedContainerExec is a container exec run on a remote host over SSH,
// through the output drain below. Only SSH targets need it: there the drain
// runs on the remote host and outlives a cancelled local ssh, whereas a
// local target's cancellation kills the whole process group, drain
// included, and a local controller (Windows) may have no POSIX shell to run
// it.
func DrainedContainerExec(engine, containerID string, args []string) CommandSpec {
	inner := ContainerExec(engine, containerID, args)
	wrapped := append([]string{"-c", containerExecDrain, "exec-drain", inner.Program}, inner.Args...)
	return NewCommandSpec("sh", wrapped)
}

// Podman's attached client removes its exec record only on normal exit. A
// broken SSH output pipe kills it with SIGPIPE and leaks that record. The
// host-side POSIX drain preserved both streams and status and prevented
// leaks in all 40 cancellation trials on morannon (2026-11-07). Keep
// draining after EPIPE.
//
// It writes no file, so a full disk on the host does not stop commands in its
// containers. The status travels on descriptor 4 and the output on 5 and 3.
// Both drains keep 4 open, so the script ends only after they have written
// everything.
// The engine answers in English, for ReportsNoSpace; it does not pass its
// environment to the container.
const containerExecDrain = `export LC_ALL=C
drain() {
    trap '' PIPE
    cat
    cat >/dev/null
}
exec 3>&1
status=$({
    {
        {
            "$@" 3>&- 4>&- 5>&-
            printf '%s\n' "$?" >&4
        } 2>&1 1>&5 | drain 3>&- 5>&- >&2
    } 5>&1 | drain >&3
} 4>&1)
exit "${status:-125}"
`
