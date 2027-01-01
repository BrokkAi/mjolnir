// Port of mj-core/src/state/session_move.rs.
//
// Durable intent for a verified stop followed by destination restoration.

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

// BareTargetFixedResourcesCode is the code of the refusal for a resource
// allocation aimed at a bare target. A surface reads the code to add its own
// remedy (a flag, a checkbox); the refusal's words are free to change.
const BareTargetFixedResourcesCode = "bare_target_fixed_resources"

type ResumeQueueDisposition string

const (
	ResumeQueueDispositionStart   ResumeQueueDisposition = "start"
	ResumeQueueDispositionDiscard ResumeQueueDisposition = "discard"
)

func (q *ResumeQueueDisposition) UnmarshalText(text []byte) error {
	switch value := ResumeQueueDisposition(text); value {
	case ResumeQueueDispositionStart, ResumeQueueDispositionDiscard:
		*q = value
		return nil
	}
	return serdeUnknownVariant(string(text), "start", "discard")
}

// UnmarshalJSON rejects null for a required disposition. Pointer fields still
// accept null as the absence of a disposition, matching Rust's Option.
func (q *ResumeQueueDisposition) UnmarshalJSON(data []byte) error {
	var value string
	if string(data) == "null" {
		return fmt.Errorf("invalid type: null, expected a queue disposition")
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	return q.UnmarshalText([]byte(value))
}

// TransferRoute is the route taken to move an archive (and optional
// `.mj/keep/` stream) between targets.
type TransferRoute string

const (
	TransferRouteSameHost     TransferRoute = "same_host"
	TransferRouteDirectPush   TransferRoute = "direct_push"
	TransferRouteDirectPull   TransferRoute = "direct_pull"
	TransferRouteDaemonStream TransferRoute = "daemon_stream"
)

func (r TransferRoute) IsDirect() bool {
	return r == TransferRouteDirectPush || r == TransferRouteDirectPull
}

func (r TransferRoute) IsPulled() bool { return r == TransferRouteDirectPull }

func (r TransferRoute) Label() string { return r.LabelMessage().In(l10n.Current()) }

func (r TransferRoute) LabelMessage() l10n.Message {
	switch r {
	case TransferRouteSameHost:
		return l10n.MsgC("transfer route", "same-host pipe")
	case TransferRouteDirectPush:
		return l10n.MsgC("transfer route", "direct push")
	case TransferRouteDirectPull:
		return l10n.MsgC("transfer route", "direct pull")
	case TransferRouteDaemonStream:
		return l10n.MsgC("transfer route", "daemon stream")
	}
	panic(fmt.Sprintf("unclassified transfer route %v", r))
}

func (r *TransferRoute) UnmarshalText(text []byte) error {
	switch value := TransferRoute(text); value {
	case TransferRouteSameHost, TransferRouteDirectPush, TransferRouteDirectPull, TransferRouteDaemonStream:
		*r = value
		return nil
	}
	return serdeUnknownVariant(string(text), "same_host", "direct_push", "direct_pull", "daemon_stream")
}

// RoutePreview is the read-only route preview for `--dry-run`. It never
// installs keys or AWS SG rules.
type RoutePreview string

const (
	RoutePreviewSameHost             RoutePreview = "same_host"
	RoutePreviewDirectOrDaemonStream RoutePreview = "direct_or_daemon_stream"
)

// Label is the route in the interface's language; only `mj move --dry-run`
// prints it.
func (r RoutePreview) Label() string {
	if r == RoutePreviewSameHost {
		return l10n.T("same-host pipe")
	}
	return l10n.T("direct host-to-host (or daemon stream fallback)")
}

func (r *RoutePreview) UnmarshalText(text []byte) error {
	switch value := RoutePreview(text); value {
	case RoutePreviewSameHost, RoutePreviewDirectOrDaemonStream:
		*r = value
		return nil
	}
	return serdeUnknownVariant(string(text), "same_host", "direct_or_daemon_stream")
}

// GrantedMoveKey is the durable ownership record for an ephemeral Move SSH
// key / known_hosts stage.
type GrantedMoveKey struct {
	Host           string  `json:"host"`
	Comment        string  `json:"comment"`
	PrivateKeyPath *string `json:"private_key_path,omitempty"`
	KnownHostsPath *string `json:"known_hosts_path,omitempty"`
	// AuthorizedKeysPath is the remote `authorized_keys` file where the
	// ephemeral public key was installed.
	AuthorizedKeysPath *string `json:"authorized_keys_path,omitempty"`
	// WorkerBin is the host-side worker binary path used to run
	// `worker authorized-keys remove`.
	WorkerBin *string `json:"worker_bin,omitempty"`
	// SSHTarget is a self-contained SSH target so deferred revocation works
	// even after the Move retires its source or another Move runs on the
	// same session.
	SSHTarget *SshTarget `json:"ssh_target,omitempty"`
	// MachineID names the machine the key was granted on, when the Move
	// knew it. Older records have none.
	MachineID *string `json:"machine_id,omitempty"`
}

func (k *GrantedMoveKey) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "host", "comment"); err != nil {
		return err
	}
	type plain GrantedMoveKey
	return stateDecodeStrict(data, (*plain)(k))
}

// GrantedEc2Rule is the durable ownership record for a shared EC2
// security-group ingress grant used by a Move.
type GrantedEc2Rule struct {
	SecurityGroupID string `json:"security_group_id"`
	CidrIP          string `json:"cidr_ip"`
	Port            uint16 `json:"port"`
}

func (r *GrantedEc2Rule) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "security_group_id", "cidr_ip", "port"); err != nil {
		return err
	}
	type plain GrantedEc2Rule
	return stateDecodeStrict(data, (*plain)(r))
}

type MoveSelection struct {
	Consent SuspendConsent `json:"consent"`
	// SkipKeepPaths is the relative `.mj/keep/` paths excluded from
	// transfer.
	SkipKeepPaths           []string                  `json:"skip_keep_paths,omitempty"`
	ClearResourceAllocation bool                      `json:"clear_resource_allocation"`
	SessionID               string                    `json:"session_id"`
	ProfileID               *string                   `json:"profile_id"`
	TargetTemplateID        *string                   `json:"target_template_id"`
	AdditionalMounts        *[]AdditionalMount        `json:"additional_mounts"`
	ResourceAllocation      SessionResourceAllocation `json:"resource_allocation"`
	// Subagents is the delegation policy for the destination. Nil keeps the
	// session's own.
	Subagents *SubagentPolicy `json:"subagents,omitempty"`
	// InheritWorkerChoices is consumed during preparation. Keep worker
	// overrides and orchestrator access when only changing the advisor or
	// enabling orchestrators. The prepared selection contains the result.
	InheritWorkerChoices bool `json:"inherit_worker_choices,omitempty"`
	// OracleChoice is the destination oracle model override; omitted retains
	// the session value.
	OracleChoice *SubagentChoice `json:"oracle_choice,omitempty"`
}

func (s *MoveSelection) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "session_id"); err != nil {
		return err
	}
	type plain MoveSelection
	aux := struct {
		*plain
		LegacyOracle       *bool                                     `json:"oracle"`
		ResourceAllocation stateUnionJSON[SessionResourceAllocation] `json:"resource_allocation"`
	}{plain: (*plain)(s)}
	if err := stateDecodeStrict(data, &aux); err != nil {
		return err
	}
	s.ResourceAllocation = aux.ResourceAllocation.V
	return nil
}

// RawConversionPreview is what moving a local checkout into an isolated
// workspace will do, shown before anything is stopped or provisioned.
//
// Every field is read from the host checkout and its remote. The dirty
// counts are deliberately not part of a move fingerprint: a running local
// session has an agent editing files, so they change under the confirmation.
type RawConversionPreview struct {
	// Checkout is the checkout that is snapshotted: a managed worktree, or
	// the user's own directory when the session opened one directly.
	Checkout string `json:"checkout"`
	// Destination is where the checkout lands inside the target.
	Destination string `json:"destination"`
	// Branch is the branch the session continues on, or nil for a detached head.
	Branch   *string  `json:"branch"`
	FetchURL string   `json:"fetch_url"`
	PushURLs []string `json:"push_urls"`
	// DefaultBranch is the branch the remote's HEAD names, which is what a
	// fresh clone starts on before the session's own branch is restored.
	DefaultBranch string `json:"default_branch"`
	// UnpushedCommits counts distinct commits reachable from the snapshot's
	// heads, selected refs and stashes but from no known origin branch.
	// Zero also covers a checkout with no usable origin branches.
	UnpushedCommits uint64 `json:"unpushed_commits"`
	StagedFiles     uint64 `json:"staged_files"`
	UnstagedFiles   uint64 `json:"unstaged_files"`
	UntrackedFiles  uint64 `json:"untracked_files"`
	UntrackedBytes  uint64 `json:"untracked_bytes"`
	// HostCheckoutRetained is true when the session opened the user's own
	// checkout, which stays on its original host untouched after the move.
	HostCheckoutRetained bool `json:"host_checkout_retained"`
	// CaptureDescription describes a captured checkout when live counts
	// cannot be known.
	CaptureDescription *string `json:"capture_description,omitempty"`
}

// Keep the real destinations for move confirmation. Only the rendered and
// serialized previews use display URLs.
func (p RawConversionPreview) display() RawConversionPreview {
	p.FetchURL = DisplayURL(p.FetchURL)
	push := make([]string, len(p.PushURLs))
	for i, url := range p.PushURLs {
		push[i] = DisplayURL(url)
	}
	p.PushURLs = push
	return p
}

func (p RawConversionPreview) MarshalJSON() ([]byte, error) {
	type plain RawConversionPreview
	return json.Marshal(plain(p.display()))
}

func (p *RawConversionPreview) UnmarshalJSON(data []byte) error {
	type plain RawConversionPreview
	return stateDecodeStrict(data, (*plain)(p))
}

// SummaryLine is the one line every surface shows: what is cloned, where it
// lands, which branch the session continues on, and where git push goes. It
// is in the interface's language; the terminal and the command line show it.
func (p RawConversionPreview) SummaryLine() string {
	p = p.display()
	push := p.FetchURL
	if len(p.PushURLs) > 0 {
		push = strings.Join(p.PushURLs, ", ")
	}
	if p.Branch == nil {
		return l10n.F("Clone %s (default branch %s) into %s on a detached head; push to %s.",
			p.FetchURL, p.DefaultBranch, p.Destination, push)
	}
	return l10n.F("Clone %s (default branch %s) into %s on branch %s; push to %s.",
		p.FetchURL, p.DefaultBranch, p.Destination, *p.Branch, push)
}

// WarningLines is what a person needs to read before the checkout moves:
// which uncommitted work travels, which does not, which commits travel, and
// what stays behind.
//
// Every surface renders these in its own warning style, so the wording
// lives here rather than in each of the TUI, the CLI, and the browser. They
// are in the interface's language; the terminal and the command line show
// them.
func (p *RawConversionPreview) WarningLines() []string {
	if p.CaptureDescription != nil {
		return []string{*p.CaptureDescription}
	}
	var lines []string
	if p.StagedFiles+p.UnstagedFiles > 0 {
		lines = append(lines, l10n.F("Staged (%d) and unstaged (%d) changes will be copied into the container.",
			p.StagedFiles, p.UnstagedFiles))
	}
	// An untracked directory counts as one item, as Git status shows it.
	if p.UntrackedFiles > 0 {
		if p.HostCheckoutRetained {
			lines = append(lines, l10n.Count(p.UntrackedFiles,
				"%d untracked item will not be copied into the container. It stays in the original checkout.",
				"%d untracked items will not be copied into the container. They stay in the original checkout.",
				p.UntrackedFiles))
		} else {
			lines = append(lines, l10n.Count(p.UntrackedFiles,
				"%d untracked item will not be copied into the container and will be lost.",
				"%d untracked items will not be copied into the container and will be lost.",
				p.UntrackedFiles))
		}
	}
	if p.StagedFiles+p.UnstagedFiles+p.UntrackedFiles > 0 {
		lines = append(lines, l10n.T("Ignored files such as build output, .env, and node_modules will not be copied."))
	}
	if p.UnpushedCommits > 0 {
		line := l10n.Count(p.UnpushedCommits, "%d commit not on %s travels in the checkpoint.",
			"%d commits not on %s travel in the checkpoint.", p.UnpushedCommits, DisplayURL(p.FetchURL))
		if p.UnpushedCommits > 200 {
			line += l10n.T(" That is a large history; consider pushing first.")
		}
		lines = append(lines, line)
	}
	if p.HostCheckoutRetained {
		lines = append(lines, l10n.F("%s stays on its original host and will no longer track this session. "+
			"Push the branch to share changes made in the container.", p.Checkout))
	}
	return lines
}

// EC2MovePreparationNotice tells a person when a Move to EC2 checks its
// destination.
const EC2MovePreparationNotice l10n.Text = "The EC2 instance will be created and checked after you confirm Move."

type DestinationChecks string

const (
	DestinationChecksChecked           DestinationChecks = "checked"
	DestinationChecksAfterProvisioning DestinationChecks = "after_provisioning"
)

// PreparedMoveDestination: the launch request is immutable for an attempt,
// including its client token.
type PreparedMoveDestination struct {
	LaunchArgs []string                 `json:"launch_args"`
	Runtime    TargetRuntimeSettings    `json:"runtime"`
	State      PreparedDestinationState `json:"state"`
}

func (d *PreparedMoveDestination) UnmarshalJSON(data []byte) error {
	type plain PreparedMoveDestination
	aux := struct {
		*plain
		State stateUnionJSON[PreparedDestinationState] `json:"state"`
	}{plain: (*plain)(d)}
	if err := stateDecodeStrict(data, &aux); err != nil {
		return err
	}
	if aux.State.V == nil {
		return fmt.Errorf("missing field `state`")
	}
	d.State = aux.State.V
	return nil
}

// PreparedDestinationState is tagged "phase", snake_case, with unknown fields
// denied.
//
//sumtype:decl
type PreparedDestinationState interface {
	isPreparedDestinationState()
}

type PreparedDestinationStateLaunchPending struct{}

type PreparedDestinationStateCreated struct {
	InstanceID string `json:"instance_id"`
}

type PreparedDestinationStateChecked struct {
	Target TargetLocator `json:"target"`
}

type PreparedDestinationStateAdopted struct {
	Target TargetLocator `json:"target"`
}

type PreparedDestinationStateCleanupPending struct {
	InstanceID *string `json:"instance_id"`
}

type PreparedDestinationStateReleased struct{}

func (PreparedDestinationStateLaunchPending) isPreparedDestinationState()  {}
func (PreparedDestinationStateCreated) isPreparedDestinationState()        {}
func (PreparedDestinationStateChecked) isPreparedDestinationState()        {}
func (PreparedDestinationStateAdopted) isPreparedDestinationState()        {}
func (PreparedDestinationStateCleanupPending) isPreparedDestinationState() {}
func (PreparedDestinationStateReleased) isPreparedDestinationState()       {}

func (PreparedDestinationStateLaunchPending) MarshalJSON() ([]byte, error) {
	return stateMarshalTagged("phase", "launch_pending", nil)
}

func (v PreparedDestinationStateCreated) MarshalJSON() ([]byte, error) {
	type plain PreparedDestinationStateCreated
	return stateMarshalTagged("phase", "created", plain(v))
}

func (v PreparedDestinationStateChecked) MarshalJSON() ([]byte, error) {
	type plain PreparedDestinationStateChecked
	return stateMarshalTagged("phase", "checked", plain(v))
}

func (v PreparedDestinationStateAdopted) MarshalJSON() ([]byte, error) {
	type plain PreparedDestinationStateAdopted
	return stateMarshalTagged("phase", "adopted", plain(v))
}

func (v PreparedDestinationStateCleanupPending) MarshalJSON() ([]byte, error) {
	type plain PreparedDestinationStateCleanupPending
	return stateMarshalTagged("phase", "cleanup_pending", plain(v))
}

func (PreparedDestinationStateReleased) MarshalJSON() ([]byte, error) {
	return stateMarshalTagged("phase", "released", nil)
}

func unmarshalPreparedDestinationState(data []byte) (PreparedDestinationState, error) {
	tag, err := stateTag(data, "phase")
	if err != nil {
		return nil, err
	}
	var target struct {
		Target stateUnionJSON[TargetLocator] `json:"target"`
	}
	switch tag {
	case "launch_pending":
		return PreparedDestinationStateLaunchPending{}, stateDecodeStrict(data, &struct{}{}, "phase")
	case "created":
		var value PreparedDestinationStateCreated
		err := stateDecodeStrict(data, &value, "phase")
		return value, err
	case "checked":
		err := stateDecodeStrict(data, &target, "phase")
		return PreparedDestinationStateChecked{target.Target.V}, err
	case "adopted":
		err := stateDecodeStrict(data, &target, "phase")
		return PreparedDestinationStateAdopted{target.Target.V}, err
	case "cleanup_pending":
		var value PreparedDestinationStateCleanupPending
		err := stateDecodeStrict(data, &value, "phase")
		return value, err
	case "released":
		return PreparedDestinationStateReleased{}, stateDecodeStrict(data, &struct{}{}, "phase")
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

func (d *PreparedMoveDestination) Target() TargetLocator {
	switch state := d.State.(type) {
	case PreparedDestinationStateChecked:
		return state.Target
	case PreparedDestinationStateAdopted:
		return state.Target
	default:
		return nil
	}
}

func (d *PreparedMoveDestination) InstanceID() (string, bool) {
	switch state := d.State.(type) {
	case PreparedDestinationStateCreated:
		return state.InstanceID, true
	case PreparedDestinationStateCleanupPending:
		if state.InstanceID != nil {
			return *state.InstanceID, true
		}
	default:
	}
	if ec2, ok := d.Target().(TargetLocatorAwsEc2); ok {
		return ec2.InstanceID, true
	}
	return "", false
}

func (d *PreparedMoveDestination) OwnsResource() bool {
	_, released := d.State.(PreparedDestinationStateReleased)
	return !released
}

// SuspendPreflightFailure marks a failed inventory. Only direct clients receive the detail.
type SuspendPreflightFailure struct {
	Detail string `json:"detail,omitempty"`
}

func (f *SuspendPreflightFailure) UnmarshalJSON(data []byte) error {
	type plain SuspendPreflightFailure
	return stateDecodeStrict(data, (*plain)(f))
}

// TerminalDetail is the detail safe to print on one terminal line, empty when
// there is none: a browser receives no detail, and target output can be
// nothing but control characters. A nil failure has no detail.
func (f *SuspendPreflightFailure) TerminalDetail() string {
	if f == nil {
		return ""
	}
	return SanitizeTerminalLine(f.Detail)
}

// DisplayNotice words the failure.
func (f *SuspendPreflightFailure) DisplayNotice() string {
	detail := f.TerminalDetail()
	if detail == "" {
		return l10n.T("Could not check what this Move would discard. The daemon log has the reason.")
	}
	return l10n.F("Could not check what this Move would discard: %s", detail)
}

type MovePreparation struct {
	// ContainerResize saves the selected size without a Move lifecycle.
	// It never interrupts the harness, transfers files or touches the queue.
	ContainerResize   bool                     `json:"container_resize,omitempty"`
	ContainerUpgrade  *ContainerUpgradePreview `json:"container_upgrade,omitempty"`
	DestinationChecks DestinationChecks        `json:"destination_checks"`
	RoutePreview      *RoutePreview            `json:"route_preview,omitempty"`
	SuspendPreflight  *SuspendPreflight        `json:"suspend_preflight,omitempty"`
	// Mutually exclusive with SuspendPreflight. Both are absent when no check was needed.
	SuspendPreflightFailure *SuspendPreflightFailure `json:"suspend_preflight_failure,omitempty"`
	// DroppedSettings is worded per request and stripped before storing the preparation.
	DroppedSettings        string        `json:"dropped_settings,omitempty"`
	DroppedSettingsMessage *l10n.Message `json:"-"`
	// SkipKeepSizes is the skipped `.mj/keep/` paths and their sizes in
	// bytes, for `--dry-run` and dialogs.
	SkipKeepSizes     []SkipKeepSize `json:"skip_keep_sizes,omitempty"`
	SourceUnavailable bool           `json:"source_unavailable"`
	// SourceRecovery is the selected recovery copy for a source confirmed
	// gone.
	SourceRecovery *MoveRecoveryNotice `json:"source_recovery,omitempty"`
	// InPlace: the destination is the source target: only the harness is
	// replaced; the container or worker root and the workspace are kept.
	InPlace bool `json:"in_place"`
	// StopsSubagents: Move stops the parent's live sub-agents before it
	// closes the source. An in-place Move keeps them running when the
	// destination harness has the mj-agents parent tools and the source
	// worker can drain sub-agent requests.
	StopsSubagents bool `json:"stops_subagents"`
	// Conversion is present only when this move converts a local checkout
	// into an isolated workspace.
	Conversion *RawConversionPreview `json:"conversion,omitempty"`
	Selection  MoveSelection         `json:"selection"`
	// SizedByDestinationDefault: the selection's size is the destination's
	// default, which a clear request resolved to. The sealed Move owns this
	// fact so that retrying the same command compares against what this Move
	// decided rather than against host state other sessions keep changing.
	SizedByDestinationDefault bool   `json:"sized_by_destination_default,omitempty"`
	SourceProfileID           string `json:"source_profile_id"`
	SourceTargetTemplateID    string `json:"source_target_template_id"`
	// CrossHarness: the destination cannot continue the native
	// conversation, because its harness or model service differs (see
	// Config.NativeContinuity), so the transcript is handed over as
	// compacted text. Stored move records keep this name.
	CrossHarness   bool                       `json:"cross_harness"`
	Active         bool                       `json:"active"`
	QueuedCommands []MaterializedQueuedPrompt `json:"queued_commands"`
	// CarriedCommands is work the source started but never finished: a prompt
	// it never sent to the agent, or a configuration change the agent never
	// answered. Move sends it at the destination whatever the queue choice,
	// which governs QueuedCommands only. Known only once the source is captured.
	CarriedCommands []MaterializedQueuedPrompt `json:"carried_commands,omitempty"`
	// LockedQueue is the queue choice already locked by an earlier retry
	// whose queue admission started. Callers may omit `--queue` on retry and
	// inherit this choice.
	LockedQueue *ResumeQueueDisposition `json:"locked_queue,omitempty"`
	Fingerprint string                  `json:"fingerprint"`
	OperationID string                  `json:"operation_id"`
}

func (p *MovePreparation) UnmarshalJSON(data []byte) error {
	type plain MovePreparation
	p.DestinationChecks = DestinationChecksChecked
	return stateDecodeStrict(data, (*plain)(p))
}

// StoppedSubagentsWarning is what a person is told before this Move stops
// the session's sub-agents. unfinishedChildren is the session verdict's
// count of sub-agents that have not handed back; idle ones are stopped
// without a word, as a suspend stops them. False when the Move keeps its
// sub-agents or none of them is working. It is in the interface's language;
// the terminal and the command line show it.
func (p *MovePreparation) StoppedSubagentsWarning(unfinishedChildren int) (string, bool) {
	if !p.StopsSubagents || unfinishedChildren <= 0 {
		return "", false
	}
	return l10n.Count(unfinishedChildren,
		"%d working sub-agent will be stopped; the session is told which when it resumes.",
		"%d working sub-agents will be stopped; the session is told which when it resumes.",
		unfinishedChildren), true
}

// MoveRecoveryNotice names the recovery copy a Move restores a lost source
// from: when it was taken, and whether it is a live checkpoint rather than a
// checkpoint archive.
type MoveRecoveryNotice struct {
	CreatedAt      string `json:"created_at"`
	LiveCheckpoint bool   `json:"live_checkpoint"`
}

// UnmarshalJSON decodes as serde's derived Deserialize does for a type with
// deny_unknown_fields and no defaults: both members are required, null is no
// value, and member names match exactly.
func (n *MoveRecoveryNotice) UnmarshalJSON(data []byte) error {
	type plain MoveRecoveryNotice
	return SerdeDecodeStruct(data, (*plain)(n), true)
}

// RecoveryHint explains how to recover a session whose source host is gone;
// false when the source is not.
func (p *MovePreparation) RecoveryHint() (string, bool) {
	recovery := p.SourceRecovery
	if recovery == nil {
		return "", false
	}
	kind := "checkpoint archive"
	if recovery.LiveCheckpoint {
		kind = "live checkpoint"
	}
	resume := "resume --session " + p.Selection.SessionID + " --target "
	var destination string
	if target := p.Selection.TargetTemplateID; target != nil && *target != p.SourceTargetTemplateID {
		destination = fmt.Sprintf("Run `%s`.", MjCommand(resume+*target))
	} else {
		destination = fmt.Sprintf("Run `%s` with a target other than %s.", MjCommand(resume+"<target>"), p.SourceTargetTemplateID)
	}
	return fmt.Sprintf("Source host is gone. Resume will restore from the %s taken at %s; later work is not included. %s",
		kind, recovery.CreatedAt, destination), true
}

// SkipKeepSize is one skipped `.mj/keep/` path and its size in bytes,
// serialized as serde writes a `(PathBuf, u64)` tuple: `[path, bytes]`.
type SkipKeepSize struct {
	Path  string
	Bytes uint64
}

func (s SkipKeepSize) MarshalJSON() ([]byte, error) {
	return json.Marshal([]any{s.Path, s.Bytes})
}

func (s *SkipKeepSize) UnmarshalJSON(data []byte) error {
	var tuple []json.RawMessage
	if err := json.Unmarshal(data, &tuple); err != nil {
		return err
	}
	if len(tuple) != 2 {
		return fmt.Errorf("invalid length %d, expected a tuple of size 2", len(tuple))
	}
	if err := json.Unmarshal(tuple[0], &s.Path); err != nil {
		return err
	}
	return json.Unmarshal(tuple[1], &s.Bytes)
}

// MoveProviderChangedCode identifies a Move refused before acceptance because
// the selected account no longer belongs to its chosen provider.
const MoveProviderChangedCode = "move_provider_changed"

// MoveConsentRequiredCode asks clients to refresh the preview before accepting a Move.
const MoveConsentRequiredCode = "move_consent_required"

type MoveSessionRequest struct {
	Preparation             MovePreparation         `json:"preparation"`
	Queue                   *ResumeQueueDisposition `json:"queue"`
	AcknowledgeInterruption bool                    `json:"acknowledge_interruption"`
	ExpectedProvider        QuotaProvider           `json:"expected_provider,omitempty"`
	// LoginRecovery marks an automatic expired-login Move. The daemon sets it
	// in process; no client sends it.
	LoginRecovery *MoveLoginRecovery `json:"-"`
}

func (r *MoveSessionRequest) UnmarshalJSON(data []byte) error {
	var decoded struct {
		Preparation             MovePreparation         `json:"preparation"`
		Queue                   *ResumeQueueDisposition `json:"queue"`
		AcknowledgeInterruption bool                    `json:"acknowledge_interruption"`
		ExpectedProvider        json.RawMessage         `json:"expected_provider,omitempty" serde:"nullable"`
	}
	// serde requires preparation and acknowledge_interruption and refuses
	// null for them; queue and expected_provider are optional.
	if err := serdejson.Decode(data, &decoded, serdejson.Options{Deny: true, RejectNull: true}); err != nil {
		return err
	}
	var provider QuotaProvider
	if len(decoded.ExpectedProvider) != 0 && !bytes.Equal(bytes.TrimSpace(decoded.ExpectedProvider), []byte("null")) {
		var err error
		provider, err = UnmarshalQuotaProviderJSON(decoded.ExpectedProvider)
		if err != nil {
			return fmt.Errorf("field `expected_provider`: %w", err)
		}
	}
	*r = MoveSessionRequest{Preparation: decoded.Preparation, Queue: decoded.Queue, AcknowledgeInterruption: decoded.AcknowledgeInterruption, ExpectedProvider: provider}
	return nil
}

const (
	MoveContainerResizeDeferred           = "container-resize-deferred"
	MoveResizeDeferredNotice    l10n.Text = "Size saved for the next container."
	MoveResizeInterruptedNotice l10n.Text = "The resize was accepted and will continue when the daemon resumes."
)

type MoveOutcome struct {
	OperationID      string  `json:"operation_id"`
	SessionID        string  `json:"session_id"`
	ProfileID        string  `json:"profile_id"`
	TargetTemplateID string  `json:"target_template_id"`
	Outcome          string  `json:"outcome"`
	Error            *string `json:"error"`
	// PublicError is the public sentence for a failed Move, captured when the
	// Move finished so a later queued turn clearing the session's last_error
	// cannot erase the notice. In-process only (serde-skipped): older clients
	// reject unknown fields, so this must not join the wire shape.
	PublicError *string `json:"-"`
	// PublicWords is PublicError in pieces, when it was made in pieces.
	PublicWords *l10n.Message `json:"-"`
	Recovery    *string       `json:"recovery"`
	// RecoveryWords is Recovery in pieces, for the notice the daemon pushes
	// to each client in its language. In-process only, as PublicError is.
	RecoveryWords *l10n.Message `json:"-"`
}

func (o *MoveOutcome) UnmarshalJSON(data []byte) error {
	type plain MoveOutcome
	return stateDecodeStrict(data, (*plain)(o))
}

type MovePhase string

const (
	MovePhaseCapturing           MovePhase = "capturing"
	MovePhaseTransferring        MovePhase = "transferring"
	MovePhaseRestoring           MovePhase = "restoring"
	MovePhaseDestinationStarting MovePhase = "destination_starting"
	MovePhaseDestinationOwns     MovePhase = "destination_owns"
	MovePhaseSourceRetired       MovePhase = "source_retired"
	MovePhaseQueueAdmitted       MovePhase = "queue_admitted"
	MovePhaseDispatchReleased    MovePhase = "dispatch_released"
	MovePhaseCompleted           MovePhase = "completed"
	MovePhaseFailed              MovePhase = "failed"
	MovePhaseCancelled           MovePhase = "cancelled"
)

func (p *MovePhase) UnmarshalText(text []byte) error {
	switch value := MovePhase(text); value {
	case MovePhaseCapturing, MovePhaseTransferring, MovePhaseRestoring, MovePhaseDestinationStarting,
		MovePhaseDestinationOwns, MovePhaseSourceRetired, MovePhaseQueueAdmitted, MovePhaseDispatchReleased,
		MovePhaseCompleted, MovePhaseFailed, MovePhaseCancelled:
		*p = value
		return nil
	}
	return serdeUnknownVariant(string(text), "capturing", "transferring", "restoring", "destination_starting",
		"destination_owns", "source_retired", "queue_admitted", "dispatch_released", "completed", "failed", "cancelled")
}

// IsActive reports whether this phase represents a Move still being
// executed.
func (p MovePhase) IsActive() bool {
	switch p {
	case MovePhaseCapturing, MovePhaseTransferring, MovePhaseRestoring, MovePhaseDestinationStarting,
		MovePhaseDestinationOwns, MovePhaseSourceRetired, MovePhaseQueueAdmitted, MovePhaseDispatchReleased:
		return true
	default:
		return false
	}
}

// DestinationOwns is true once the cross-target Move has crossed its commit
// point and the destination durably owns the session.
func (p MovePhase) DestinationOwns() bool {
	return p == MovePhaseDestinationOwns || p == MovePhaseSourceRetired || p == MovePhaseQueueAdmitted
}

// LegacyMovePhase is the pre-148 MovePhase variants kept solely for startup
// recovery of in-flight legacy MoveOperation records across an upgrade.
type LegacyMovePhase string

const (
	LegacyMovePhasePreparing           LegacyMovePhase = "preparing"
	LegacyMovePhaseClosingSource       LegacyMovePhase = "closing_source"
	LegacyMovePhaseResumingDestination LegacyMovePhase = "resuming_destination"
	LegacyMovePhaseStartingQueue       LegacyMovePhase = "starting_queue"
	LegacyMovePhaseCompleted           LegacyMovePhase = "completed"
	LegacyMovePhaseFailed              LegacyMovePhase = "failed"
	LegacyMovePhaseCancelled           LegacyMovePhase = "cancelled"
)

func (p *LegacyMovePhase) UnmarshalText(text []byte) error {
	switch value := LegacyMovePhase(text); value {
	case LegacyMovePhasePreparing, LegacyMovePhaseClosingSource, LegacyMovePhaseResumingDestination,
		LegacyMovePhaseStartingQueue, LegacyMovePhaseCompleted, LegacyMovePhaseFailed, LegacyMovePhaseCancelled:
		*p = value
		return nil
	}
	return serdeUnknownVariant(string(text), "preparing", "closing_source", "resuming_destination", "starting_queue",
		"completed", "failed", "cancelled")
}

func (p LegacyMovePhase) IsActive() bool {
	switch p {
	case LegacyMovePhasePreparing, LegacyMovePhaseClosingSource, LegacyMovePhaseResumingDestination,
		LegacyMovePhaseStartingQueue:
		return true
	default:
		return false
	}
}

// LegacyMoveSelection is the pre-149 MoveSelection fields preserved when
// converting a retryable legacy Move across an upgrade (ignores removed
// legacy fields such as `workspace`).
type LegacyMoveSelection struct {
	SessionID               string                    `json:"session_id"`
	ProfileID               *string                   `json:"profile_id"`
	TargetTemplateID        *string                   `json:"target_template_id"`
	AdditionalMounts        *[]AdditionalMount        `json:"additional_mounts"`
	ResourceAllocation      SessionResourceAllocation `json:"resource_allocation"`
	ClearResourceAllocation bool                      `json:"clear_resource_allocation"`
	Subagents               *SubagentPolicy           `json:"subagents"`
	OracleChoice            *SubagentChoice           `json:"oracle_choice"`
}

func (s *LegacyMoveSelection) UnmarshalJSON(data []byte) error {
	type plain LegacyMoveSelection
	aux := struct {
		*plain
		ResourceAllocation stateUnionJSON[SessionResourceAllocation] `json:"resource_allocation"`
	}{plain: (*plain)(s)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	s.ResourceAllocation = aux.ResourceAllocation.V
	return nil
}

// LegacyMoveOperation is the pre-149 MoveOperation shape decoded only during
// startup recovery so an upgraded daemon can roll back source-owned legacy
// moves, finish forward destination-owned legacy moves, or preserve
// retryable failed/cancelled moves.
type LegacyMoveOperation struct {
	Selection                   *LegacyMoveSelection      `json:"selection"`
	QuotaStopReason             *string                   `json:"quota_stop_reason"`
	QuotaContinuation           *QuotaMoveContinuation    `json:"quota_continuation"`
	PreparedDestination         *PreparedMoveDestination  `json:"prepared_destination"`
	AcknowledgeInterruption     bool                      `json:"acknowledge_interruption"`
	Handoff                     *CheckpointMetadata       `json:"handoff"`
	SourceCheckpointOnly        bool                      `json:"source_checkpoint_only"`
	InPlace                     bool                      `json:"in_place"`
	OperationID                 string                    `json:"operation_id"`
	SourceProfileID             string                    `json:"source_profile_id"`
	SourceTargetTemplateID      string                    `json:"source_target_template_id"`
	SourceTarget                TargetLocator             `json:"source_target"`
	SourceNativeSessionID       *string                   `json:"source_native_session_id"`
	InheritedResourceAllocation SessionResourceAllocation `json:"inherited_resource_allocation"`
	InheritedAdditionalMounts   []AdditionalMount         `json:"inherited_additional_mounts"`
	SourceAdditionalMounts      []AdditionalMount         `json:"source_additional_mounts"`
	SourceResourceAllocation    SessionResourceAllocation `json:"source_resource_allocation"`
	DestinationTarget           TargetLocator             `json:"destination_target"`
	DestinationNativeSessionID  *string                   `json:"destination_native_session_id"`
	DestinationStoreID          *string                   `json:"destination_store_id"`
	ConfigurationFingerprint    string                    `json:"configuration_fingerprint"`
	Checkpoint                  *CheckpointMetadata       `json:"checkpoint"`
	RecoverySession             *SessionRecord            `json:"recovery_session"`
	Queue                       ResumeQueueDisposition    `json:"queue"`
	Phase                       LegacyMovePhase           `json:"phase"`
	QueueAdmissionStarted       bool                      `json:"queue_admission_started"`
	QueueAdmissionFinished      bool                      `json:"queue_admission_finished"`
	CancellationRequested       bool                      `json:"cancellation_requested"`
	CreatedAt                   string                    `json:"created_at"`
	UpdatedAt                   string                    `json:"updated_at"`
	Error                       *string                   `json:"error"`
}

// MarshalJSON writes the legacy mount lists as [], as serde writes a Vec.
func (o LegacyMoveOperation) MarshalJSON() ([]byte, error) {
	type plain LegacyMoveOperation
	if o.InheritedAdditionalMounts == nil {
		o.InheritedAdditionalMounts = []AdditionalMount{}
	}
	if o.SourceAdditionalMounts == nil {
		o.SourceAdditionalMounts = []AdditionalMount{}
	}
	return json.Marshal(plain(o))
}

func (o *LegacyMoveOperation) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "operation_id", "source_profile_id", "source_target_template_id", "queue",
		"phase", "created_at", "updated_at"); err != nil {
		return err
	}
	type plain LegacyMoveOperation
	aux := struct {
		*plain
		SourceTarget                stateUnionJSON[TargetLocator]             `json:"source_target"`
		InheritedResourceAllocation stateUnionJSON[SessionResourceAllocation] `json:"inherited_resource_allocation"`
		SourceResourceAllocation    stateUnionJSON[SessionResourceAllocation] `json:"source_resource_allocation"`
		DestinationTarget           stateUnionJSON[TargetLocator]             `json:"destination_target"`
	}{plain: (*plain)(o)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	o.SourceTarget = aux.SourceTarget.V
	o.InheritedResourceAllocation = aux.InheritedResourceAllocation.V
	o.SourceResourceAllocation = aux.SourceResourceAllocation.V
	o.DestinationTarget = aux.DestinationTarget.V
	return nil
}

// RetainedArchives is every checkpoint archive this legacy Move still
// references for retry or recovery.
func (o *LegacyMoveOperation) RetainedArchives() []*CheckpointMetadata {
	if o.IsResolved() {
		return nil
	}
	var archives []*CheckpointMetadata
	if o.Handoff != nil {
		archives = append(archives, o.Handoff)
	}
	if o.Checkpoint != nil && !slices.ContainsFunc(archives, func(existing *CheckpointMetadata) bool {
		return existing.ArchivePath == o.Checkpoint.ArchivePath
	}) {
		archives = append(archives, o.Checkpoint)
	}
	return archives
}

// IsResolved reports whether this legacy Move has no remaining work,
// retryable archive, or prepared destination and can safely be deleted on
// upgrade.
func (o *LegacyMoveOperation) IsResolved() bool {
	switch o.Phase {
	case LegacyMovePhaseCompleted:
		return true
	case LegacyMovePhaseFailed, LegacyMovePhaseCancelled:
		return !o.QueueAdmissionStarted && o.Handoff == nil && o.Checkpoint == nil && o.PreparedDestination == nil
	default:
		return false
	}
}

// NeedsRecovery reports whether startup recovery must actively roll back or
// finish forward this legacy Move.
func (o *LegacyMoveOperation) NeedsRecovery() bool {
	return o.Phase.IsActive() || (o.QueueAdmissionStarted && !o.QueueAdmissionFinished)
}

// IntoRetryableMoveOperation converts a retryable inactive (Failed /
// Cancelled) legacy Move into a current MoveOperation so retry state and
// archive retention survive upgrade.
func (o *LegacyMoveOperation) IntoRetryableMoveOperation(sessionID string) MoveOperation {
	selection := MoveSelection{SessionID: sessionID}
	if sel := o.Selection; sel != nil {
		selection.ClearResourceAllocation = sel.ClearResourceAllocation
		if sel.SessionID != "" {
			selection.SessionID = sel.SessionID
		}
		selection.ProfileID = cloneStringPointer(sel.ProfileID)
		selection.TargetTemplateID = cloneStringPointer(sel.TargetTemplateID)
		if sel.AdditionalMounts != nil {
			mounts := slices.Clone(*sel.AdditionalMounts)
			selection.AdditionalMounts = &mounts
		}
		selection.ResourceAllocation = sel.ResourceAllocation
		selection.Subagents = sel.Subagents
		selection.OracleChoice = sel.OracleChoice
	}
	checkpoint := o.Handoff
	if checkpoint == nil {
		checkpoint = o.Checkpoint
	}
	phase := MovePhaseFailed
	if o.Phase == LegacyMovePhaseCancelled {
		phase = MovePhaseCancelled
	}
	return MoveOperation{
		QuotaStopReason:             o.QuotaStopReason,
		QuotaContinuation:           o.QuotaContinuation,
		PreparedDestination:         o.PreparedDestination,
		AcknowledgeInterruption:     o.AcknowledgeInterruption,
		SourceCheckpointOnly:        o.SourceCheckpointOnly,
		InPlace:                     o.InPlace,
		OperationID:                 o.OperationID,
		Selection:                   selection,
		SourceProfileID:             o.SourceProfileID,
		SourceTargetTemplateID:      o.SourceTargetTemplateID,
		SourceTarget:                o.SourceTarget,
		SourceNativeSessionID:       o.SourceNativeSessionID,
		InheritedResourceAllocation: o.InheritedResourceAllocation,
		InheritedAdditionalMounts:   slices.Clone(o.InheritedAdditionalMounts),
		SourceAdditionalMounts:      slices.Clone(o.SourceAdditionalMounts),
		SourceResourceAllocation:    o.SourceResourceAllocation,
		DestinationTarget:           o.DestinationTarget,
		DestinationNativeSessionID:  o.DestinationNativeSessionID,
		DestinationStoreID:          o.DestinationStoreID,
		ConfigurationFingerprint:    o.ConfigurationFingerprint,
		Checkpoint:                  checkpoint,
		RecoverySession:             o.RecoverySession,
		Queue:                       o.Queue,
		Phase:                       phase,
		QueueAdmissionStarted:       o.QueueAdmissionStarted,
		QueueAdmissionFinished:      o.QueueAdmissionFinished,
		CancellationRequested:       o.CancellationRequested,
		CreatedAt:                   o.CreatedAt,
		UpdatedAt:                   o.UpdatedAt,
		Error:                       o.Error,
	}
}

// StoredMoveOperation is the result of decoding a stored MoveOperation JSON
// row: exactly one of Current and Legacy is set.
type StoredMoveOperation struct {
	Current *MoveOperation
	Legacy  *LegacyMoveOperation
}

// DecodeStoredMoveOperationJSON decodes a stored row as the current shape,
// else as the legacy one; when neither reads, the current shape's error is
// returned.
func DecodeStoredMoveOperationJSON(text string) (StoredMoveOperation, error) {
	var current MoveOperation
	currentErr := json.Unmarshal([]byte(text), &current)
	if currentErr == nil {
		return StoredMoveOperation{Current: &current}, nil
	}
	var legacy LegacyMoveOperation
	if err := json.Unmarshal([]byte(text), &legacy); err == nil {
		return StoredMoveOperation{Legacy: &legacy}, nil
	}
	return StoredMoveOperation{}, currentErr
}

func (s StoredMoveOperation) OperationID() string {
	if s.Current != nil {
		return s.Current.OperationID
	}
	return s.Legacy.OperationID
}

func (s StoredMoveOperation) IsActive() bool {
	if s.Current != nil {
		return s.Current.IsActive()
	}
	return s.Legacy.Phase.IsActive()
}

// QuotaMoveContinuation is the continuation chosen once on the destination
// before queue admission.
type QuotaMoveContinuation string

const (
	QuotaMoveContinuationPrompt     QuotaMoveContinuation = "prompt"
	QuotaMoveContinuationResumeGoal QuotaMoveContinuation = "resume_goal"
)

// MoveSourceSnapshot is the durable metadata for a cross-target Move archive
// that remains on the source target and streams directly to the
// destination (never installed on the daemon as `session.checkpoint`).
type MoveSourceSnapshot struct {
	// ArchivePath is the archive path on the source target.
	ArchivePath string `json:"archive_path"`
	// Sha256 is the verified SHA-256 digest of the source-target archive.
	Sha256 string `json:"sha256"`
	// Manifest is the archive manifest returned by the source worker at
	// export time.
	Manifest *ArchiveManifest `json:"manifest,omitempty"`
	// QueuedPrompts is the queued prompts captured at the source barrier for
	// post-commit admission.
	QueuedPrompts []CanonicalQueuedPrompt `json:"queued_prompts,omitempty"`
	// Mailbox is the pending worker mail captured at the source barrier for
	// post-commit admission.
	Mailbox *CanonicalMailbox `json:"mailbox,omitempty"`
	// UncertainSteering is the uncertain steering captured at the same
	// barrier as the queue.
	UncertainSteering *CanonicalUncertainSteering `json:"uncertain_steering,omitempty"`
}

func (s *MoveSourceSnapshot) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "archive_path", "sha256"); err != nil {
		return err
	}
	type plain MoveSourceSnapshot
	return stateDecodeStrict(data, (*plain)(s))
}

// InPlaceMoveStateKind is the stage of an in-place Move's worker dispatch
// hold (Rust's InPlaceMoveState variants).
type InPlaceMoveStateKind int

const (
	// InPlaceMoveStateUnfenced: no worker dispatch hold is owned, and the
	// destination harness has not completed an in-place reload.
	InPlaceMoveStateUnfenced InPlaceMoveStateKind = iota
	// InPlaceMoveStateHoldingDispatch: worker dispatch hold is owned on
	// ExpectedStoreID; destination reload has not yet been observed as
	// committed.
	InPlaceMoveStateHoldingDispatch
	// InPlaceMoveStateDestinationCommitted: the destination launch committed
	// on disk and was applied to the session record, while a cross-harness
	// transcript handoff is still owed on the live relay before dispatch may
	// resume.
	InPlaceMoveStateDestinationCommitted
	// InPlaceMoveStateHandoffComplete: the destination harness started and
	// any required cross-harness transcript handoff is installed; the
	// dispatch hold is still owned until queue actions and hold release
	// finish.
	InPlaceMoveStateHandoffComplete
	// InPlaceMoveStateSettledOnDestination: the dispatch hold has been
	// released after the destination harness started and any required
	// transcript handoff completed.
	InPlaceMoveStateSettledOnDestination
)

// InPlaceMoveState is the single durable state of an in-place Move's worker
// dispatch hold, destination commit, and cross-harness transcript handoff.
// ExpectedStoreID and HeldCommandIDsList belong to the three fenced kinds;
// the zero value is Unfenced.
type InPlaceMoveState struct {
	Kind               InPlaceMoveStateKind
	ExpectedStoreID    string
	HeldCommandIDsList []string
}

func (s *InPlaceMoveState) fenced() bool {
	switch s.Kind {
	case InPlaceMoveStateHoldingDispatch, InPlaceMoveStateDestinationCommitted, InPlaceMoveStateHandoffComplete:
		return true
	case InPlaceMoveStateUnfenced, InPlaceMoveStateSettledOnDestination:
		return false
	}
	panic(fmt.Sprintf("unclassified in-place move state %v", s.Kind))
}

// ExpectedStoreIDOf is the store the dispatch hold is owned on, for a
// fenced state. (Rust expected_store_id; renamed because ExpectedStoreID is
// a field.)
func (s *InPlaceMoveState) ExpectedStoreIDOf() (string, bool) {
	if s.fenced() {
		return s.ExpectedStoreID, true
	}
	return "", false
}

func (s *InPlaceMoveState) IsFenced() bool {
	_, ok := s.ExpectedStoreIDOf()
	return ok
}

// HeldCommandIDs is the command IDs the worker's hold captured, none for an
// unfenced state.
func (s *InPlaceMoveState) HeldCommandIDs() []string {
	if s.fenced() {
		return s.HeldCommandIDsList
	}
	return nil
}

func (s *InPlaceMoveState) DestinationCommitted() bool {
	switch s.Kind {
	case InPlaceMoveStateDestinationCommitted, InPlaceMoveStateHandoffComplete, InPlaceMoveStateSettledOnDestination:
		return true
	default:
		return false
	}
}

func (s *InPlaceMoveState) HandoffComplete() bool {
	return s.Kind == InPlaceMoveStateHandoffComplete || s.Kind == InPlaceMoveStateSettledOnDestination
}

func (s *InPlaceMoveState) FencesCredentials() bool {
	return s.Kind == InPlaceMoveStateHoldingDispatch || s.Kind == InPlaceMoveStateDestinationCommitted
}

// FenceDispatch takes the dispatch hold for storeID, or moves it to the new
// store while preserving the current stage and captured command IDs.
func (s *InPlaceMoveState) FenceDispatch(storeID string) {
	switch s.Kind {
	case InPlaceMoveStateUnfenced:
		*s = InPlaceMoveState{Kind: InPlaceMoveStateHoldingDispatch, ExpectedStoreID: storeID, HeldCommandIDsList: []string{}}
	case InPlaceMoveStateSettledOnDestination:
		*s = InPlaceMoveState{Kind: InPlaceMoveStateHandoffComplete, ExpectedStoreID: storeID, HeldCommandIDsList: []string{}}
	default:
		s.ExpectedStoreID = storeID
	}
}

// RecordHeldCommandIDs records the command IDs captured by the worker's
// hold, only when none are recorded yet.
func (s *InPlaceMoveState) RecordHeldCommandIDs(ids []string) {
	if !s.fenced() {
		return
	}
	if len(s.HeldCommandIDsList) == 0 && len(ids) != 0 {
		s.HeldCommandIDsList = ids
	}
}

// MarkDestinationCommitted records that the destination launch committed on
// disk. Monotonic: a state that is already committed never moves backwards.
func (s *InPlaceMoveState) MarkDestinationCommitted() {
	switch s.Kind {
	case InPlaceMoveStateHoldingDispatch:
		s.Kind = InPlaceMoveStateDestinationCommitted
	case InPlaceMoveStateUnfenced:
		// Rust's debug_assert: a programming error, checked where Rust's
		// debug builds check it (tests); a release build leaves the state.
		if testing.Testing() {
			panic("mark_destination_committed requires a fenced in-place Move")
		}
	case InPlaceMoveStateDestinationCommitted, InPlaceMoveStateHandoffComplete, InPlaceMoveStateSettledOnDestination:
	}
}

// MarkHandoffComplete records that the destination harness started and any
// required cross-harness transcript handoff is installed.
func (s *InPlaceMoveState) MarkHandoffComplete() {
	switch s.Kind {
	case InPlaceMoveStateHoldingDispatch, InPlaceMoveStateDestinationCommitted:
		s.Kind = InPlaceMoveStateHandoffComplete
	case InPlaceMoveStateUnfenced:
		*s = InPlaceMoveState{Kind: InPlaceMoveStateSettledOnDestination}
	case InPlaceMoveStateHandoffComplete, InPlaceMoveStateSettledOnDestination:
	}
}

// ReleaseFence releases the dispatch hold after the destination started.
// Releasing while a cross-harness handoff is still owed is a programming
// error.
func (s *InPlaceMoveState) ReleaseFence() {
	switch s.Kind {
	case InPlaceMoveStateHoldingDispatch:
		*s = InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}
	case InPlaceMoveStateHandoffComplete:
		*s = InPlaceMoveState{Kind: InPlaceMoveStateSettledOnDestination}
	case InPlaceMoveStateDestinationCommitted:
		// Rust's debug_assert: a programming error, checked where Rust's
		// debug builds check it (tests); a release build unfences.
		if testing.Testing() {
			panic("cannot release in-place Move fence while cross-harness transcript handoff is still owed")
		}
		*s = InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}
	case InPlaceMoveStateUnfenced, InPlaceMoveStateSettledOnDestination:
	}
}

// AbortFence abandons the fence because the destination reload failed or
// the whole environment was replaced by a full restore.
func (s *InPlaceMoveState) AbortFence() {
	switch s.Kind {
	case InPlaceMoveStateHandoffComplete, InPlaceMoveStateSettledOnDestination:
		*s = InPlaceMoveState{Kind: InPlaceMoveStateSettledOnDestination}
	default:
		*s = InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}
	}
}

// MoveSourceReport records the active source pointer, including a nil pointer.
type MoveSourceReport struct {
	Directory *string `json:"directory"`
}

// MoveRefusal keeps the refusal that ended a failed Move across rewrites
// of its published sentence.
type MoveRefusal struct {
	// Sentence is the refusal's sentence (Refusal.Sentence), in pieces.
	Sentence l10n.Message `json:"sentence"`
	// IsRecovery means the refusal already says how to recover the source
	// (its checkout is missing), so no other guidance follows.
	IsRecovery bool `json:"is_recovery,omitempty"`
}

type MoveOperation struct {
	SourceReport    *MoveSourceReport         `json:"source_report,omitempty"`
	AcceptedOrigins map[string]AcceptedOrigin `json:"accepted_origins,omitempty"`
	// QuotaStopReason is the daemon-owned continuation after an automatic
	// quota profile switch.
	QuotaStopReason         *string                `json:"quota_stop_reason,omitempty"`
	QuotaCompletedCommandID *string                `json:"quota_completed_command_id,omitempty"`
	QuotaContinuation       *QuotaMoveContinuation `json:"quota_continuation,omitempty"`
	// LoginRecovery binds an automatic expired-login Move to the failed turn
	// whose authentication retry the worker still owes. Nil for every other
	// Move, including every Move stored before it existed.
	LoginRecovery           *MoveLoginRecovery       `json:"login_recovery,omitempty"`
	PreparedDestination     *PreparedMoveDestination `json:"prepared_destination,omitempty"`
	AcceptedPreparation     *MovePreparation         `json:"accepted_preparation,omitempty"`
	AcknowledgeInterruption bool                     `json:"acknowledge_interruption"`
	// TransferRoute is the route chosen for cross-target archive and
	// `.mj/keep/` transfer.
	TransferRoute *TransferRoute `json:"transfer_route,omitempty"`
	// Consent is the typed suspend consent captured for this Move.
	Consent SuspendConsent `json:"consent"`
	// SkipKeepPaths is the relative `.mj/keep/` paths excluded from
	// transfer.
	SkipKeepPaths []string `json:"skip_keep_paths,omitempty"`
	// GrantedKeys is the ephemeral SSH keys / known_hosts files owned by
	// this Move (persisted before install).
	GrantedKeys []GrantedMoveKey `json:"granted_keys,omitempty"`
	// GrantedEc2Rules is the shared EC2 security-group ingress rules used by
	// this Move (persisted before install).
	GrantedEc2Rules []GrantedEc2Rule `json:"granted_ec2_rules,omitempty"`
	// InPlaceContinuationCommandID: in-place Move: operation-derived command
	// ID for `SubmitFront` continuation.
	InPlaceContinuationCommandID *string `json:"in_place_continuation_command_id,omitempty"`
	// InPlaceState: in-place Move: the single durable owner of the dispatch
	// hold, the destination commit, and the cross-harness transcript
	// handoff. The flat `in_place_*` JSON fields are preserved by the wire
	// conversion (MarshalJSON and UnmarshalJSON).
	InPlaceState InPlaceMoveState `json:"-"`
	// DeferredEnvironmentChanges is the environment changes deferred until
	// the session's environment is next recreated.
	DeferredEnvironmentChanges []string `json:"deferred_environment_changes,omitempty"`
	// SourceSnapshot is the source-target Move snapshot streamed directly to
	// the destination without staging on daemon disk or overwriting
	// `session.checkpoint`.
	SourceSnapshot *MoveSourceSnapshot `json:"source_snapshot,omitempty"`
	// SourceCheckpointOnly keeps the source harness stopped across recovery
	// until destination restoration.
	SourceCheckpointOnly bool `json:"source_checkpoint_only"`
	// InPlace: the destination is the source target: only the harness is
	// replaced; the container or worker root and the workspace are kept.
	InPlace                bool          `json:"in_place"`
	OperationID            string        `json:"operation_id"`
	Selection              MoveSelection `json:"selection"`
	SourceProfileID        string        `json:"source_profile_id"`
	SourceTargetTemplateID string        `json:"source_target_template_id"`
	SourceTarget           TargetLocator `json:"source_target"`
	SourceNativeSessionID  *string       `json:"source_native_session_id"`
	// InheritedResourceAllocation is the frozen request inherited by the
	// destination when selection says keep.
	InheritedResourceAllocation SessionResourceAllocation `json:"inherited_resource_allocation,omitempty"`
	InheritedAdditionalMounts   []AdditionalMount         `json:"inherited_additional_mounts,omitempty"`
	// SourceAdditionalMounts and SourceResourceAllocation are applied source
	// settings, used only for source recovery.
	SourceAdditionalMounts     []AdditionalMount         `json:"source_additional_mounts"`
	SourceResourceAllocation   SessionResourceAllocation `json:"source_resource_allocation"`
	DestinationTarget          TargetLocator             `json:"destination_target"`
	DestinationNativeSessionID *string                   `json:"destination_native_session_id"`
	DestinationStoreID         *string                   `json:"destination_store_id"`
	ConfigurationFingerprint   string                    `json:"configuration_fingerprint"`
	Checkpoint                 *CheckpointMetadata       `json:"checkpoint"`
	// RecoverySession is the stopped identity retained across partially
	// written resume conversions.
	RecoverySession *SessionRecord         `json:"recovery_session"`
	Queue           ResumeQueueDisposition `json:"queue"`
	Phase           MovePhase              `json:"phase"`
	// QueueAdmissionStarted is a durable boundary: once set, never restore
	// or replay on another relay.
	QueueAdmissionStarted  bool         `json:"queue_admission_started"`
	QueueAdmissionFinished bool         `json:"queue_admission_finished"`
	CancellationRequested  bool         `json:"cancellation_requested"`
	CreatedAt              string       `json:"created_at"`
	UpdatedAt              string       `json:"updated_at"`
	Error                  *string      `json:"error"`
	Refusal                *MoveRefusal `json:"refusal,omitempty"`
}

// MarshalJSON writes Rust's MoveOperationSerialize: every field in
// declaration order, then the flat in_place_* fields InPlaceState stands
// for, so rows that are not DestinationCommitted read exactly as before the
// state machine existed.
func (o MoveOperation) MarshalJSON() ([]byte, error) {
	type plain MoveOperation
	var expectedStoreID *string
	if store, ok := o.InPlaceState.ExpectedStoreIDOf(); ok {
		expectedStoreID = &store
	}
	return SerdeJSON(struct {
		*plain
		InPlaceExpectedStoreID      *string  `json:"in_place_expected_store_id,omitempty"`
		InPlaceHeldCommandIDs       []string `json:"in_place_held_command_ids,omitempty"`
		InPlaceHarnessRestarted     bool     `json:"in_place_harness_restarted"`
		InPlaceDestinationCommitted bool     `json:"in_place_destination_committed,omitempty"`
	}{
		plain:                       (*plain)(&o),
		InPlaceExpectedStoreID:      expectedStoreID,
		InPlaceHeldCommandIDs:       o.InPlaceState.HeldCommandIDs(),
		InPlaceHarnessRestarted:     o.InPlaceState.HandoffComplete(),
		InPlaceDestinationCommitted: o.InPlaceState.Kind == InPlaceMoveStateDestinationCommitted,
	})
}

// UnmarshalJSON reads Rust's MoveOperationWire (deny_unknown_fields) and
// derives InPlaceState from its flat in_place_* fields.
func (o *MoveOperation) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "operation_id", "selection", "source_profile_id", "source_target_template_id",
		"source_additional_mounts", "configuration_fingerprint", "queue", "phase", "queue_admission_started",
		"queue_admission_finished", "cancellation_requested", "created_at", "updated_at"); err != nil {
		return err
	}
	// serde reads these #[serde(default)] members as bool and Vec, neither of
	// which takes a present null.
	if err := stateRefuseNullMembers(data, [][2]string{
		{"in_place_destination_committed", "a boolean"},
		{"in_place_harness_restarted", "a boolean"},
		{"in_place_held_command_ids", "a sequence"},
	}); err != nil {
		return err
	}
	type plain MoveOperation
	aux := struct {
		*plain
		SourceTarget                stateUnionJSON[TargetLocator]             `json:"source_target"`
		InheritedResourceAllocation stateUnionJSON[SessionResourceAllocation] `json:"inherited_resource_allocation"`
		SourceResourceAllocation    stateUnionJSON[SessionResourceAllocation] `json:"source_resource_allocation"`
		DestinationTarget           stateUnionJSON[TargetLocator]             `json:"destination_target"`
		InPlaceExpectedStoreID      *string                                   `json:"in_place_expected_store_id"`
		InPlaceHeldCommandIDs       []string                                  `json:"in_place_held_command_ids"`
		InPlaceHarnessRestarted     bool                                      `json:"in_place_harness_restarted"`
		InPlaceDestinationCommitted bool                                      `json:"in_place_destination_committed"`
	}{plain: (*plain)(o)}
	if err := stateDecodeStrict(data, &aux); err != nil {
		return err
	}
	o.SourceTarget = aux.SourceTarget.V
	o.InheritedResourceAllocation = aux.InheritedResourceAllocation.V
	o.SourceResourceAllocation = aux.SourceResourceAllocation.V
	o.DestinationTarget = aux.DestinationTarget.V
	held := aux.InPlaceHeldCommandIDs
	if held == nil {
		held = []string{}
	}
	switch {
	case aux.InPlaceExpectedStoreID != nil && aux.InPlaceHarnessRestarted:
		o.InPlaceState = InPlaceMoveState{Kind: InPlaceMoveStateHandoffComplete, ExpectedStoreID: *aux.InPlaceExpectedStoreID, HeldCommandIDsList: held}
	case aux.InPlaceExpectedStoreID != nil && aux.InPlaceDestinationCommitted:
		o.InPlaceState = InPlaceMoveState{Kind: InPlaceMoveStateDestinationCommitted, ExpectedStoreID: *aux.InPlaceExpectedStoreID, HeldCommandIDsList: held}
	case aux.InPlaceExpectedStoreID != nil:
		o.InPlaceState = InPlaceMoveState{Kind: InPlaceMoveStateHoldingDispatch, ExpectedStoreID: *aux.InPlaceExpectedStoreID, HeldCommandIDsList: held}
	case aux.InPlaceHarnessRestarted:
		o.InPlaceState = InPlaceMoveState{Kind: InPlaceMoveStateSettledOnDestination}
	case !aux.InPlaceDestinationCommitted:
		o.InPlaceState = InPlaceMoveState{Kind: InPlaceMoveStateUnfenced}
	default:
		return errors.New("invalid MoveOperation: in_place_destination_committed requires in_place_expected_store_id")
	}
	return nil
}

// stateRefuseNullMembers is serde's refusal of a present null for a member
// whose type is not an Option; each pair is a member name and its type in
// serde's words.
func stateRefuseNullMembers(data []byte, members [][2]string) error {
	fields, err := decodeObject(data)
	if err != nil {
		return err
	}
	for _, member := range members {
		if raw, ok := fields[member[0]]; ok && string(bytes.TrimSpace(raw)) == "null" {
			return fmt.Errorf("invalid type: null, expected %s", member[1])
		}
	}
	return nil
}

// QueueCommandIDs is every command a retained Move queue can resubmit,
// including quota continuation.
func (o *MoveOperation) QueueCommandIDs(canonical *CanonicalSessionSnapshot) map[string]struct{} {
	return o.QueueCommandIDsFromPrompts(canonical.QueuedPrompts)
}

func (o *MoveOperation) QueueCommandIDsFromPrompts(queuedPrompts []CanonicalQueuedPrompt) map[string]struct{} {
	ids := map[string]struct{}{}
	for _, queued := range queuedPrompts {
		ids[queued.CommandID] = struct{}{}
	}
	if o.QuotaStopReason != nil {
		ids[GeneratedPromptQuotaRetry.CommandID(o.OperationID)] = struct{}{}
	}
	return ids
}

// CaptureContainerSettings captures the two independently owned facts at
// acceptance of each attempt: what the source runs with, and what the Move
// inherits where its selection names nothing (inherited, from
// StateState.MoveInheritedSettings).
func (o *MoveOperation) CaptureContainerSettings(source *SessionRecord, inherited AppliedContainerSettings) {
	applied := AppliedContainerSettingsOf(source)
	o.SourceResourceAllocation = applied.ResourceAllocation
	o.SourceAdditionalMounts = append([]AdditionalMount{}, applied.AdditionalMounts...)
	if o.Selection.ResourceAllocation == nil && !o.Selection.ClearResourceAllocation {
		o.InheritedResourceAllocation = inherited.ResourceAllocation
	} else {
		o.InheritedResourceAllocation = nil
	}
	if o.Selection.AdditionalMounts == nil {
		o.InheritedAdditionalMounts = slices.Clone(inherited.AdditionalMounts)
	} else {
		o.InheritedAdditionalMounts = nil
	}
}

// DestinationContainerSettings returns the accepted settings for display
// and provisioning. An inherited value remains omitted in a retry request.
func (o *MoveOperation) DestinationContainerSettings() ContainerSettings {
	mounts := o.InheritedAdditionalMounts
	if o.Selection.AdditionalMounts != nil {
		mounts = *o.Selection.AdditionalMounts
	}
	allocation := o.Selection.ResourceAllocation
	if o.Selection.ClearResourceAllocation {
		allocation = nil
	} else if allocation == nil {
		allocation = o.InheritedResourceAllocation
	}
	return ContainerSettings{AdditionalMounts: slices.Clone(mounts), ResourceAllocation: allocation}
}

// NoticeCommandID identifies the conversation's line about this Move, so the
// relay records it once however often it is submitted.
func (o *MoveOperation) NoticeCommandID() string { return o.OperationID + "-notice" }

// SettingsNoticeCommandID identifies the conversation's line about the
// container settings this Move removed.
func (o *MoveOperation) SettingsNoticeCommandID() string {
	return MoveSettingsNoticeCommandID(o.OperationID)
}

// MoveSettingsNoticeCommandID is SettingsNoticeCommandID for a Move that is
// known by its ID alone.
func MoveSettingsNoticeCommandID(operationID string) string { return operationID + "-settings-notice" }

// InPlaceMoveNotice describes what the caller settling the Move observed.
// The final phase alone cannot distinguish a successful Move from recovery.
type InPlaceMoveNotice int

const (
	NoInPlaceMoveNotice InPlaceMoveNotice = iota
	InPlaceMoveFinished
	InPlaceMoveCancelledAfterSwitch
	InPlaceMoveFailedAfterSwitch
	InPlaceMoveReloadFailed
	InPlaceMoveEnvironmentLost
	InPlaceMoveHandoffMissing
)

// SwitchedInPlaceNotice uses whole sentences so a translation can reorder them.
func (o *MoveOperation) SwitchedInPlaceNotice(notice InPlaceMoveNotice) *l10n.Message {
	if !o.InPlace {
		return nil
	}
	profile, target := o.SourceProfileID, o.SourceTargetTemplateID
	if o.Selection.ProfileID != nil {
		profile = *o.Selection.ProfileID
	}
	if o.Selection.TargetTemplateID != nil {
		target = *o.Selection.TargetTemplateID
	}
	if notice != InPlaceMoveFinished && notice != InPlaceMoveHandoffMissing && profile == o.SourceProfileID {
		return nil
	}
	var words l10n.Message
	switch notice {
	case NoInPlaceMoveNotice:
		return nil
	case InPlaceMoveCancelledAfterSwitch:
		words = l10n.Msg("Switched from %s / %s to %s / %s in place. The Move was cancelled, but the session kept the new profile.",
			o.SourceProfileID, o.SourceTargetTemplateID, profile, target)
	case InPlaceMoveFailedAfterSwitch:
		words = l10n.Msg("Switched from %s / %s to %s / %s in place. The Move failed, but the session kept the new profile.",
			o.SourceProfileID, o.SourceTargetTemplateID, profile, target)
	case InPlaceMoveReloadFailed:
		words = l10n.Msg("Switched from %s / %s to %s / %s in place. The reload failed, but the session kept the new profile.",
			o.SourceProfileID, o.SourceTargetTemplateID, profile, target)
	case InPlaceMoveEnvironmentLost:
		words = l10n.Msg("Switched from %s / %s to %s / %s in place. The environment was lost before the Move finished.",
			o.SourceProfileID, o.SourceTargetTemplateID, profile, target)
	case InPlaceMoveHandoffMissing:
		words = l10n.Msg("The Move failed because the destination did not confirm the handoff. The session is running. Check queued work before resending anything.")
	case InPlaceMoveFinished:
		switch {
		case o.Queue == ResumeQueueDispositionDiscard:
			// Discarding the queue also drops a quota switch's continuation.
			words = l10n.Msg("Switched from %s / %s to %s / %s in place; the workspace and environment were kept. Queued work was discarded; ready and idle. The interrupted prompt was not replayed.",
				o.SourceProfileID, o.SourceTargetTemplateID, profile, target)
		case o.LoginRecovery != nil:
			words = l10n.Msg("Switched from %s to %s in place because the login for %s expired; the workspace and environment were kept. Queued work was accepted.",
				o.SourceProfileID, profile, o.SourceProfileID)
		case o.QuotaStopReason != nil:
			// It does not say that the interrupted work continues: a child that
			// handed back has its continuation refused or withdrawn.
			words = l10n.Msg("Switched from %s to %s in place because %s; the workspace and environment were kept. Queued work was accepted.",
				o.SourceProfileID, profile, *o.QuotaStopReason)
		default:
			words = l10n.Msg("Switched from %s / %s to %s / %s in place; the workspace and environment were kept. Queued work was accepted. The interrupted prompt was not replayed.",
				o.SourceProfileID, o.SourceTargetTemplateID, profile, target)
		}
	}
	return &words
}

// IsResolved: explicit Resume resolves a cancelled Move by finishing its
// queue without ever admitting it. Its archives are then historical, just
// as for a completed Move, and cannot make a later Move a retry.
func (o *MoveOperation) IsResolved() bool {
	return o.Phase == MovePhaseCompleted ||
		(o.Phase == MovePhaseCancelled && !o.QueueAdmissionStarted && o.QueueAdmissionFinished)
}

// RetainsSourceEnvironment reports whether this Move retains its source
// environment before destination ownership commits. Both in-place Moves
// (which never recreate the target) and cross-target Moves before
// DestinationOwns keep the source intact so any pre-commit interruption or
// failure rolls back to the source instead of tearing it down before a
// destination exists.
func (o *MoveOperation) RetainsSourceEnvironment() bool {
	return o.InPlace || (!o.Phase.DestinationOwns() && !o.QueueAdmissionStarted)
}

func (o *MoveOperation) RestoreArtifact() *CheckpointMetadata {
	return o.Checkpoint
}

func (o *MoveOperation) RetainsCheckpoint() bool {
	return (!o.IsResolved() && o.Phase != MovePhaseCancelled) ||
		o.QueueAdmissionIncomplete()
}

// RetainedArchives is every checkpoint archive this Move keeps on disk. The
// startup archive sweep and the superseded-checkpoint prune both ask this
// one question, so neither can delete an archive the Move still restores
// from.
func (o *MoveOperation) RetainedArchives() []*CheckpointMetadata {
	if !o.RetainsCheckpoint() || o.Checkpoint == nil {
		return nil
	}
	return []*CheckpointMetadata{o.Checkpoint}
}

// CheckpointRetained reports whether an unfinished Move still has the
// checkpoint a retry restores.
//
// The Move record owns this fact. When its archive is found missing, the
// reference is removed from the record, so the recovery guidance, the API
// and the retry admission all read the loss from here.
func (o *MoveOperation) CheckpointRetained() bool {
	return !o.IsResolved() && (o.RestoreArtifact() != nil || o.SourceSnapshot != nil)
}

// AwaitsWorkerReload reports whether this in-place Move owns its worker's
// dispatch hold and so owns the retry too.
//
// An in-place Move transfers no archive: the worker holds the state a retry
// resumes, behind InPlaceState's store fence and the hold named by
// OperationID.
// The worker may already have committed or started the reload this Move
// asked for while the daemon lost the reply, so the next attempt must be
// this Move again (same OperationID), never a new one that the worker's
// hold would refuse and that would overwrite the record the fence lives in.
//
// The store fence is cleared only once the session record matches what the
// worker holds (or the hold is released), so a Failed or Cancelled Move that
// still carries it is awaited just as an active one.
func (o *MoveOperation) AwaitsWorkerReload() bool {
	return o.InPlace && !o.IsResolved() && o.InPlaceState.IsFenced()
}

// FencesInPlaceCredentials is whether a cross-harness destination handoff
// still gates credential synchronization for this in-place Move.
func (o *MoveOperation) FencesInPlaceCredentials() bool {
	return o.InPlace && o.InPlaceState.FencesCredentials()
}

// RetryRetained reports whether a retry of this Move has something to
// resume: a checkpoint, the worker-held reload of an in-place Move, or the
// queued work a destination has begun to admit. Every offer of a retry and
// every check that permits one asks here.
func (o *MoveOperation) RetryRetained() bool {
	return o.CheckpointRetained() || o.AwaitsWorkerReload() || o.QueueAdmissionIncomplete()
}

// QueueAdmissionIncomplete means the destination already owns queued work.
// Only the exact accepted Move can finish admitting it.
func (o *MoveOperation) QueueAdmissionIncomplete() bool {
	return o.QueueAdmissionStarted && !o.QueueAdmissionFinished
}

// MoveQueueHeldRefusal directs the caller to finish the accepted Move.
func MoveQueueHeldRefusal() Refusal {
	return RefusalPreconditionf("Move has not finished transferring queued input. Retry Move with the same destination.").Final()
}

// HoldsRetryState reports whether a retry must repeat the sealed selection
// of this Move, which then also supplies the retry's defaults.
func (o *MoveOperation) HoldsRetryState() bool {
	return o.HoldsSourceEnvironment() || o.AwaitsWorkerReload() || o.QueueAdmissionIncomplete()
}

// OffersRetry reports whether a surface should offer to retry this failed
// or cancelled Move.
func (o *MoveOperation) OffersRetry() bool {
	return (o.Phase == MovePhaseFailed || o.Phase == MovePhaseCancelled) && o.RetryRetained()
}

// HoldsSourceEnvironment reports whether this unfinished cross-target Move
// holds its sealed source environment (the target, its worker root and the
// checkout) for an explicit retry. While it does, Resume would recreate what
// the Move promised to keep, so only a retried Move or Destroy may act on
// the session.
//
// An in-place Move never seals its source. Until the destination commits,
// the session record is the source; afterwards it is the destination. The
// worker's fence (AwaitsWorkerReload) is the only state a retry resumes.
func (o *MoveOperation) HoldsSourceEnvironment() bool {
	return !o.InPlace && o.RetainsSourceEnvironment() && !o.IsResolved() && o.RecoverySession != nil
}

// ParkedMoveBootRefusal leaves a wake with its owner until recovery can
// determine whether the destination already accepted work.
func ParkedMoveBootRefusal(sessionID string) Refusal {
	return RefusalPreconditionf("Move is still starting this session's worker. Mjolnir retries automatically. To request cancellation, run `%s`. If the target is unreachable, restore access so Mjolnir can check whether the Move took effect.", MjCommand("move --cancel --session "+sessionID)).Final()
}

// ParkedMoveContainerMissingRefusal leaves recovery of retained storage to Resume.
func ParkedMoveContainerMissingRefusal() Refusal {
	return RefusalPreconditionf("Move's destination container is gone. Resume the session to check what can be recovered.").Final()
}

// ParkedMoveDestinationStartingRefusal applies after the destination took
// the Move, when cancelling the original wake can no longer restore the source.
func ParkedMoveDestinationStartingRefusal() Refusal {
	return RefusalPreconditionf("Move's destination worker is still starting. Restore target access if needed and retry once the worker is ready.").Final()
}

// MoveEnvironmentHeldRefusal applies while a Move holds its source for a retry.
func MoveEnvironmentHeldRefusal() Refusal {
	return RefusalPreconditionf("Move still holds this environment. Retry Move with the same destination.").Final()
}

func (o *MoveOperation) IsActive() bool {
	return o.Phase.IsActive()
}

// RetainsStoppedSession reports whether a legacy Move still owns retry state.
func (o *LegacyMoveOperation) RetainsStoppedSession() bool { return !o.IsResolved() }

// CanRetry reports whether the Move retains an actionable retry.
func (o *MoveOperation) CanRetry(pinned bool) bool {
	return o.OffersRetry() || (pinned && (o.Phase == MovePhaseFailed || o.Phase == MovePhaseCancelled) && !o.IsResolved())
}

// RetainsStoppedSession reports whether a stopped session is still owned by a Move.
func (o *MoveOperation) RetainsStoppedSession(pinned bool) bool {
	return o.IsActive() || o.HoldsRetryState() || o.CanRetry(pinned)
}

// AcceptsStoppedDecisionProposal reports whether the Move is executing.
func (o *MoveOperation) AcceptsStoppedDecisionProposal() bool {
	return o.IsActive() || o.QueueAdmissionIncomplete()
}

// IsAutomaticSwitch reports a Move the daemon starts on its own after a
// provider refusal, which never has permission to stop sub-agents.
func (o *MoveOperation) IsAutomaticSwitch() bool {
	return o.QuotaStopReason != nil || o.LoginRecovery != nil
}

// MoveLoginRecovery is the failed turn an automatic expired-login Move
// carries: the turn's completed ordinal and the access-token hash the
// provider refused. The worker's own authentication retry continues that
// turn on the destination's login.
type MoveLoginRecovery struct {
	CompletedOrdinal uint64 `json:"completed_ordinal"`
	RejectedLogin    string `json:"rejected_login"`
}

// OwedBy reports whether the worker publishing operational still owes the
// authentication retry of this failed turn. AuthenticationRetryIntent is the
// rejected login hash of the failed turn the worker still owes a retry for;
// the worker clears it when anything newer is accepted or started, so it alone
// proves the turn is still the last. TurnCompletion is that turn's completion
// identity. The daemon checks it at preparation and acceptance and the worker
// at its reload admission: this is the one predicate.
//
// HeldLoginFingerprint is the login the worker holds now. A worker that holds
// a login other than the rejected one submits the retry itself (RetryOwner),
// so a Move would take the session away from a login that can continue the
// turn. A worker that holds no readable login (nil) cannot submit it, so the
// Move is still owed.
//
// Only the worker's serialized reload admission decides that the Move
// commits, on the login it holds then. Once the Move holds dispatch, credential
// deliveries to the worker are drained and refused, so a source sign-in not yet
// delivered is ordered after the Move. Every earlier check is a pre-check.
func (b *MoveLoginRecovery) OwedBy(operational *RelayOperationalState) bool {
	return operational.AuthenticationRetryIntent != nil && *operational.AuthenticationRetryIntent == b.RejectedLogin &&
		operational.TurnCompletion != nil && operational.TurnCompletion.CompletedOrdinal == b.CompletedOrdinal &&
		(operational.HeldLoginFingerprint == nil || *operational.HeldLoginFingerprint == b.RejectedLogin)
}
