// Port of mj-core/src/suspend_consent.rs.

// Typed suspend/move consent and preflight contracts shared across the
// checkpoint engine, daemon wire protocol, store, CLI, TUI, and web viewer.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// InterruptSuspendRefusalCode is the refusal code of a suspend refusal that
// explicit interrupt consent clears: busy work a stop would lose. Clients
// that offer to suspend with interrupt read this code, never the words.
const InterruptSuspendRefusalCode = "suspend_needs_interrupt"

// InterruptSuspendRefusalf is a suspend refusal that explicit interrupt
// consent clears; format and args are what l10n.F takes.
func InterruptSuspendRefusalf(format l10n.Text, args ...any) Refusal {
	return RefusalPreconditionf(format, args...).WithCode(InterruptSuspendRefusalCode)
}

type CheckoutKey struct {
	RepositoryID string `json:"repository_id"`
	CheckoutPath string `json:"checkout_path"`
}

// DefaultCheckoutKey is Rust's Default: the `workspace` repository with an
// empty checkout path.
func DefaultCheckoutKey() CheckoutKey { return CheckoutKey{RepositoryID: "workspace"} }

func (k *CheckoutKey) UnmarshalJSON(data []byte) error {
	type plain CheckoutKey
	if err := agentRequireFields(data, "repository_id", "checkout_path"); err != nil {
		return err
	}
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*k = CheckoutKey(decoded)
	return nil
}

// UntrackedItemKind names an UntrackedItem variant; the values are the wire
// tags.
type UntrackedItemKind string

const (
	UntrackedItemPath             UntrackedItemKind = "Path"
	UntrackedItemNestedRepository UntrackedItemKind = "NestedRepository"
	UntrackedItemStash            UntrackedItemKind = "Stash"
	UntrackedItemKeepDir          UntrackedItemKind = "KeepDir"
)

// UntrackedItem is one thing a checkpoint would not keep. KeepDir
// covers the entire checkout's keep directory.
type UntrackedItem struct {
	Kind     UntrackedItemKind
	Checkout CheckoutKey
	Path     string
	Commit   string
	Message  string
}

type untrackedItemFile struct {
	Checkout *CheckoutKey `json:"checkout"`
	Path     *string      `json:"path,omitempty"`
}

type untrackedItemStash struct {
	Checkout *CheckoutKey `json:"checkout"`
	Commit   *string      `json:"commit"`
	Message  *string      `json:"message"`
}

func (i UntrackedItem) MarshalJSON() ([]byte, error) {
	var body any
	switch i.Kind {
	case UntrackedItemPath, UntrackedItemNestedRepository:
		body = untrackedItemFile{Checkout: &i.Checkout, Path: &i.Path}
	case UntrackedItemKeepDir:
		body = untrackedItemFile{Checkout: &i.Checkout}
	case UntrackedItemStash:
		body = untrackedItemStash{Checkout: &i.Checkout, Commit: &i.Commit, Message: &i.Message}
	default:
		return nil, fmt.Errorf("invalid untracked item kind %q", i.Kind)
	}
	return json.Marshal(map[string]any{string(i.Kind): body})
}

func (i *UntrackedItem) UnmarshalJSON(data []byte) error {
	var tagged map[string]json.RawMessage
	if err := json.Unmarshal(data, &tagged); err != nil {
		return err
	}
	if len(tagged) != 1 {
		return errors.New("invalid type: expected an UntrackedItem variant")
	}
	for tag, body := range tagged {
		switch kind := UntrackedItemKind(tag); kind {
		case UntrackedItemPath, UntrackedItemNestedRepository, UntrackedItemKeepDir:
			var file untrackedItemFile
			if err := json.Unmarshal(body, &file); err != nil {
				return err
			}
			switch {
			case file.Checkout == nil:
				return errors.New("missing field `checkout`")
			case kind == UntrackedItemKeepDir:
				*i = UntrackedItem{Kind: UntrackedItemKeepDir, Checkout: *file.Checkout}
			case file.Path == nil:
				return errors.New("missing field `path`")
			default:
				*i = UntrackedItem{Kind: kind, Checkout: *file.Checkout, Path: *file.Path}
			}
		case UntrackedItemStash:
			var stash untrackedItemStash
			if err := json.Unmarshal(body, &stash); err != nil {
				return err
			}
			switch {
			case stash.Checkout == nil:
				return errors.New("missing field `checkout`")
			case stash.Commit == nil:
				return errors.New("missing field `commit`")
			case stash.Message == nil:
				return errors.New("missing field `message`")
			}
			*i = UntrackedItem{Kind: kind, Checkout: *stash.Checkout, Commit: *stash.Commit, Message: *stash.Message}
		default:
			return fmt.Errorf("unknown variant `%s`, expected one of `Path`, `NestedRepository`, `Stash`, `KeepDir`", tag)
		}
	}
	return nil
}

// DisplayPath qualifies a Git path with the linked worktree.
func (k CheckoutKey) DisplayPath(path string) string {
	return JoinForSSH(SshHostOsPosix, k.CheckoutPath, path)
}

// ScopedPath quotes the full repository:checkout:path once. An empty path
// names the checkout itself.
func (k CheckoutKey) ScopedPath(path string) string {
	parts := []string{}
	for _, part := range []string{k.RepositoryID, k.CheckoutPath, path} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return VisiblePath(strings.Join(parts, ":"))
}

// DisplayLabel identifies a worktree without making a stash or operation
// look like a file.
func (k CheckoutKey) DisplayLabel(label string) string {
	if k == (CheckoutKey{}) {
		return label
	}
	return k.ScopedPath("") + ": " + label
}

// DiscardConsent applies to the whole session, even if its contents change.
type DiscardConsent bool

func (c DiscardConsent) MarshalJSON() ([]byte, error) {
	if c {
		return []byte(`"Any"`), nil
	}
	return []byte(`"None"`), nil
}

func (c *DiscardConsent) UnmarshalJSON(data []byte) error {
	var word string
	if err := json.Unmarshal(data, &word); err == nil {
		if word != "None" && word != "Any" {
			return errors.New("expected None or Any")
		}
		*c = word == "Any"
		return nil
	}
	// Older clients and saved suspends and moves recorded the items shown.
	var legacy map[string][]json.RawMessage
	if err := json.Unmarshal(data, &legacy); err != nil {
		return err
	}
	shown := legacy["Shown"]
	if len(legacy) != 1 || shown == nil {
		return errors.New("expected a Shown array")
	}
	*c = len(shown) != 0
	return nil
}

type GitOperationKind string

const (
	GitOperationKindMerge      GitOperationKind = "Merge"
	GitOperationKindRebase     GitOperationKind = "Rebase"
	GitOperationKindCherryPick GitOperationKind = "CherryPick"
	GitOperationKindRevert     GitOperationKind = "Revert"
	GitOperationKindAm         GitOperationKind = "Am"
	GitOperationKindBisect     GitOperationKind = "Bisect"
)

func (k *GitOperationKind) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch kind := GitOperationKind(text); kind {
	case GitOperationKindMerge, GitOperationKindRebase, GitOperationKindCherryPick,
		GitOperationKindRevert, GitOperationKindAm, GitOperationKindBisect:
		*k = kind
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected one of `Merge`, `Rebase`, `CherryPick`, `Revert`, `Am`, `Bisect`", text)
}

// String is Rust's Display: the Git command's name.
func (k GitOperationKind) String() string { //l10n:ignore Git's own name for the operation
	switch k {
	case GitOperationKindMerge:
		return "merge"
	case GitOperationKindRebase:
		return "rebase"
	case GitOperationKindCherryPick:
		return "cherry-pick"
	case GitOperationKindRevert:
		return "revert"
	case GitOperationKindAm:
		return "am"
	case GitOperationKindBisect:
		return "bisect"
	}
	return string(k)
}

type GitOperation struct {
	Checkout CheckoutKey      `json:"checkout"`
	Kind     GitOperationKind `json:"kind"`
}

func (o GitOperation) DisplayName() string { return o.Checkout.DisplayLabel(o.Kind.String()) }

func (o *GitOperation) UnmarshalJSON(data []byte) error {
	type plain GitOperation
	if err := agentRequireFields(data, "checkout", "kind"); err != nil {
		return err
	}
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*o = GitOperation(decoded)
	return nil
}

type CaptureConsent struct {
	Untracked  DiscardConsent `json:"untracked"`
	Operations DiscardConsent `json:"operations"`
	// MoveKeep: older workers ignore this field and keep requiring consent
	// for these files. They cannot silently discard them because of the new
	// exemption.
	MoveKeep *MoveKeepSpec `json:"move_keep,omitempty"`
}

// SuspendConsent is the consent persisted on `sessions.closing_consent`
// when a suspend is accepted, and sent over the daemon wire and HTTP API.
// Serialized with deny_unknown_fields.
type SuspendConsent struct {
	Interrupt           bool           `json:"interrupt,omitempty"`
	DiscardUntracked    DiscardConsent `json:"discard_untracked"`
	AbortOperations     DiscardConsent `json:"abort_operations"`
	WithoutCheckpoint   bool           `json:"without_checkpoint"`
	ConfirmNoCheckpoint bool           `json:"confirm_no_checkpoint,omitempty"`
	// HistoryOnly saves a verified checkpoint of the conversation history
	// and native harness artifacts without the workspace's Git state.
	HistoryOnly bool `json:"history_only,omitempty"`
}

// ConfirmsWorkspaceDiscard is the session-wide authorization to retire a
// checkout even when the session has no complete recovery copy.
func (c *SuspendConsent) ConfirmsWorkspaceDiscard() bool {
	return c != nil && c.WithoutCheckpoint && c.ConfirmNoCheckpoint
}

// Older sessions store these refusal formats in their failure messages.
const _ = l10n.Text("history-only and without-checkpoint suspend are mutually exclusive")

// Validate refuses a history-only suspend that also skips the checkpoint.
func (c *SuspendConsent) Validate() error {
	if c.WithoutCheckpoint && c.HistoryOnly {
		return RefusalPreconditionf("history-only and without-checkpoint are mutually exclusive")
	}
	return nil
}

func (c *SuspendConsent) UnmarshalJSON(data []byte) error {
	type plain SuspendConsent
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded); err != nil {
		return err
	}
	*c = SuspendConsent(decoded)
	return nil
}

func (c *SuspendConsent) CaptureConsent() CaptureConsent {
	return CaptureConsent{
		Untracked:  c.DiscardUntracked,
		Operations: c.AbortOperations,
	}
}

type UntrackedPath struct {
	Checkout CheckoutKey `json:"checkout"`
	Path     string      `json:"path"`
}

func (p *UntrackedPath) UnmarshalJSON(data []byte) error {
	type plain UntrackedPath
	if err := agentRequireFields(data, "checkout", "path"); err != nil {
		return err
	}
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*p = UntrackedPath(decoded)
	return nil
}

// SuspendUntrackedStash is serialized with deny_unknown_fields.
type SuspendUntrackedStash struct {
	Checkout CheckoutKey `json:"checkout"`
	Commit   string      `json:"commit"`
	Message  string      `json:"message"`
}

func (s *SuspendUntrackedStash) UnmarshalJSON(data []byte) error {
	type plain SuspendUntrackedStash
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "checkout", "commit", "message"); err != nil {
		return err
	}
	*s = SuspendUntrackedStash(decoded)
	return nil
}

// KeepDir describes a nonempty directory on the target. The controller
// supplies its title from the session records.
type KeepDir struct {
	SessionID    string        `json:"session_id,omitempty"`
	Checkout     CheckoutKey   `json:"checkout"`
	Path         string        `json:"path"`
	Title        string        `json:"title"`
	TitleMessage *l10n.Message `json:"-"`
}

type keepDirPlain KeepDir

// keepDirWire adds the exact path when Path is not valid UTF-8.
type keepDirWire struct {
	*keepDirPlain
	EncodedPath string `json:"encoded_path,omitempty"`
}

func (d KeepDir) MarshalJSON() ([]byte, error) {
	return SerdeJSON(keepDirWire{(*keepDirPlain)(&d), EncodedPathOf(d.Path)})
}

func (d *KeepDir) UnmarshalJSON(data []byte) error {
	wire := keepDirWire{keepDirPlain: (*keepDirPlain)(d)}
	err := json.Unmarshal(data, &wire)
	if err == nil && wire.EncodedPath != "" {
		d.Path, err = DecodePath(wire.EncodedPath)
	}
	return err
}

// Localize renders generated titles and remedies for the requesting client.
// Session titles and unknown directory names are left as entered.
func (p *SuspendPreflight) Localize(loc l10n.Localizer) {
	for i, dir := range p.KeepDirs {
		if dir.TitleMessage != nil {
			p.KeepDirs[i].Title = dir.TitleMessage.In(loc)
		}
	}
	for i, blocker := range p.Blockers {
		if blocker.RemedyMessage != nil {
			p.Blockers[i].Remedy = blocker.RemedyMessage.In(loc)
		}
	}
}

// SuspendBlocker is serialized with deny_unknown_fields.
type SuspendBlocker struct {
	Kind          string        `json:"kind"`
	Paths         []string      `json:"paths"`
	Remedy        string        `json:"remedy"`
	RemedyMessage *l10n.Message `json:"-"`
	// SkipPaths lists descendants the source permits Move to skip under this session's keep directory.
	SkipPaths []string `json:"skip_paths,omitempty"`
}

// SuspendBlockerUnsealedMoveSource is the kind of the blocker for a Move
// cancelled across targets before it sealed a checkpoint. It comes from the
// Move's record, not from Git, so it names no paths and the session's agent
// cannot clear it.
const SuspendBlockerUnsealedMoveSource = "unsealed_move_source"

// SuspendBlockerUncopyableKeepFiles is the kind of the blocker for `.mj/keep/`
// paths that a Move carries but cannot copy.
const SuspendBlockerUncopyableKeepFiles = "uncopyable_keep_files"

// SuspendBlockerMissingManagedCheckout is also the refusal code returned
// after preflight; it names no paths.
const SuspendBlockerMissingManagedCheckout = "missing_managed_checkout"

// Title is the English title for the agent's cleanup prompt.
func (b *SuspendBlocker) Title() string { return b.TitleMessage().English() }

// DisplayTitle is the title in the terminal's language.
func (b *SuspendBlocker) DisplayTitle() string { return b.TitleMessage().In(l10n.Current()) }

// TitleMessage keeps the title for each reader, showing unknown kinds as supplied.
func (b *SuspendBlocker) TitleMessage() l10n.Message {
	switch kind := b.NormalizedKind(); kind {
	case "untracked":
		return l10n.Msg("Untracked items")
	case "operation_in_progress":
		return l10n.Msg("Git operation in progress")
	case "dirty_submodule":
		return l10n.Msg("Dirty submodule")
	case "missing_managed_origin":
		return l10n.Msg("Missing Git origin")
	case SuspendBlockerMissingManagedCheckout:
		return l10n.Msg("Missing working directory")
	case "origin_removed_by_teardown":
		return l10n.Msg("Origin depends on clone")
	case "unrepresented_git_state":
		return l10n.Msg("External worktrees & Git state")
	case "unreadable_checkout":
		return l10n.Msg("Folders Git cannot read")
	case "hidden_tracked_edits":
		return l10n.Msg("Hidden tracked edits")
	case "intent_to_add":
		return l10n.Msg("Intent-to-add files")
	case "untracked_submodule_registration":
		return l10n.Msg("Untracked submodule registration")
	case "tracked_keep_files":
		return l10n.Msg("Tracked .mj/keep files")
	case SuspendBlockerUncopyableKeepFiles:
		return l10n.Msg(".mj/keep files that cannot be copied")
	case SuspendBlockerUnsealedMoveSource:
		return l10n.Msg("Cancelled Move without a sealed checkpoint")
	default:
		return l10n.Msg("%s", kind)
	}
}

// IsAutoFixable says whether Mjolnir can repair the blocker itself.
func (b *SuspendBlocker) IsAutoFixable() bool {
	kind := b.NormalizedKind()
	return kind == "hidden_tracked_edits" || kind == "unrepresented_git_state"
}

// NormalizedKind is the snake_case kind code, also for a legacy Rust Debug
// `SnapshotRefused` string emitted by an older remote worker.
func (b *SuspendBlocker) NormalizedKind() string {
	raw := b.Kind
	prefix := raw
	if end := strings.IndexFunc(raw, func(c rune) bool {
		return !(c < 0x80 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'))
	}); end >= 0 {
		prefix = raw[:end]
	}
	switch prefix {
	case "Untracked", "untracked":
		return "untracked"
	case "OperationInProgress", "operation_in_progress":
		return "operation_in_progress"
	case "DirtySubmodule", "dirty_submodule":
		return "dirty_submodule"
	case "MissingManagedOrigin", "missing_managed_origin":
		return "missing_managed_origin"
	case "OriginRemovedByTeardown", "origin_removed_by_teardown":
		return "origin_removed_by_teardown"
	case "UnrepresentedGitState", "unrepresented_git_state":
		return "unrepresented_git_state"
	case "UnreadableCheckout", "unreadable_checkout":
		return "unreadable_checkout"
	case "HiddenTrackedEdits", "hidden_tracked_edits":
		return "hidden_tracked_edits"
	case "IntentToAdd", "intent_to_add":
		return "intent_to_add"
	case "UntrackedSubmoduleRegistration", "untracked_submodule_registration":
		return "untracked_submodule_registration"
	case "TrackedKeepFiles", "tracked_keep_files":
		return "tracked_keep_files"
	}
	return raw
}

// HasAutoFixableBlockers says whether any blocker can be repaired by
// Mjolnir.
func (p *SuspendPreflight) HasAutoFixableBlockers() bool {
	for index := range p.Blockers {
		if p.Blockers[index].IsAutoFixable() {
			return true
		}
	}
	return false
}

// SuspendBlockedRefusal refuses a suspend whose checkout still has blockers.
func SuspendBlockedRefusal(blockers []SuspendBlocker) Refusal {
	return RefusalPreconditionf("Cannot suspend until these blockers are resolved:\n%s", formatBlockersMessage(blockers))
}

// StopBlockedRefusal reports checkout blockers shared by other ways to stop a session.
func StopBlockedRefusal(blockers []SuspendBlocker) Refusal {
	return RefusalPreconditionf("cannot stop the session until these blockers are resolved:\n%s", formatBlockersMessage(blockers))
}

// MoveBlockedRefusal refuses a Move whose source checkout still has blockers.
func MoveBlockedRefusal(blockers []SuspendBlocker) Refusal {
	return RefusalPreconditionf("cannot move until these blockers are resolved:\n%s", formatBlockersMessage(blockers))
}

// formatBlockersMessage keeps the numbered headings and fixes translatable.
// Paths are literal data, so even a long list takes just one message argument.
func formatBlockersMessage(blockers []SuspendBlocker) l10n.Message {
	if len(blockers) == 0 {
		return l10n.Message{}
	}
	parts := make([]any, len(blockers))
	for i := range blockers {
		b := &blockers[i]
		title := b.TitleMessage()
		heading := l10n.Msg("%d. %s", i+1, title)
		if count := len(b.Paths); count > 0 {
			heading = l10n.CountMsg(count, "%d. %s (%d item)", "%d. %s (%d items)", i+1, title, count)
		}
		var paths strings.Builder
		for _, path := range b.Paths {
			fmt.Fprintf(&paths, "  - %s\n", VisiblePath(path))
		}
		fix := l10n.Msg("  %s", l10n.Msg("Fix: %s", b.visibleRemedy()))
		parts[i] = l10n.Msg("%s\n%s%s", heading, paths.String(), fix)
	}
	return l10n.Msg("\n%s\n", joinReplyParts(parts, func(left, right any) l10n.Message {
		return l10n.Msg("%s\n\n%s", left, right)
	}))
}

// Checkpoint workers send plain text. Use the daemon's own remedy message
// only while its text still matches.
func (b *SuspendBlocker) visibleRemedy() l10n.Message {
	if msg := b.RemedyMessage; msg != nil && !msg.IsZero() && (b.Remedy == "" || msg.English() == b.Remedy) {
		return msg.WithQuotes(VisibleText)
	}
	return l10n.Msg("%s", VisibleText(b.Remedy))
}

// FormatBlockerCleanupPrompt is the prompt that asks a session to resolve
// its suspend blockers.
func FormatBlockerCleanupPrompt(blockers []SuspendBlocker) string {
	var text strings.Builder
	text.WriteString("Inspect and resolve these suspend blockers. Preserve or push wanted work, then report when ready to suspend.\n")
	for index := range blockers {
		blocker := &blockers[index]
		fmt.Fprintf(&text, "\n%s\n", blocker.Title())
		for _, path := range blocker.Paths {
			fmt.Fprintf(&text, "- %s\n", VisiblePath(path))
		}
		fmt.Fprintf(&text, "Fix: %s\n", VisibleText(blocker.Remedy))
	}
	return text.String()
}

func (b SuspendBlocker) MarshalJSON() ([]byte, error) {
	type plain SuspendBlocker
	b.Paths = workerLaunchNonNilSlice(b.Paths)
	return json.Marshal(plain(b))
}

func (b *SuspendBlocker) UnmarshalJSON(data []byte) error {
	type plain SuspendBlocker
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "kind", "paths", "remedy"); err != nil {
		return err
	}
	*b = SuspendBlocker(decoded)
	return nil
}

// ExistingCheckpointSummary is serialized with deny_unknown_fields.
type ExistingCheckpointSummary struct {
	Verified   bool    `json:"verified"`
	CreatedAt  *string `json:"created_at,omitempty"`
	AgeSeconds *uint64 `json:"age_seconds,omitempty"`
}

func (s *ExistingCheckpointSummary) UnmarshalJSON(data []byte) error {
	type plain ExistingCheckpointSummary
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "verified"); err != nil {
		return err
	}
	*s = ExistingCheckpointSummary(decoded)
	return nil
}

// DryRunEstimate is serialized with deny_unknown_fields.
type DryRunEstimate struct {
	GitDeltaBytes             *uint64 `json:"git_delta_bytes,omitempty"`
	GitDeltaUnavailableReason *string `json:"git_delta_unavailable_reason,omitempty"`
	SessionStateBytes         *uint64 `json:"session_state_bytes,omitempty"`
	KeepDirBytes              uint64  `json:"keep_dir_bytes"`
	TransferRoute             *string `json:"transfer_route,omitempty"`
}

func (e *DryRunEstimate) UnmarshalJSON(data []byte) error {
	type plain DryRunEstimate
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "keep_dir_bytes"); err != nil {
		return err
	}
	*e = DryRunEstimate(decoded)
	return nil
}

// WorkerPreflightRepo is target-side input for `mj-worker suspend-preflight
// --spec -`. Serialized with deny_unknown_fields.
type WorkerPreflightRepo struct {
	ID             string    `json:"id"`
	Path           string    `json:"path"`
	Raw            bool      `json:"raw"`
	ExcludeCommits *[]string `json:"exclude_commits,omitempty"`
	KeepDir        *string   `json:"keep_dir,omitempty"`
	OriginOverride *string   `json:"origin_override,omitempty"`
	// AcceptedOriginOverride is serialized only when set.
	AcceptedOriginOverride bool `json:"accepted_origin_override,omitempty"`
}

func (r *WorkerPreflightRepo) UnmarshalJSON(data []byte) error {
	type plain WorkerPreflightRepo
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "id", "path"); err != nil {
		return err
	}
	*r = WorkerPreflightRepo(decoded)
	return nil
}

// WorkerSuspendPreflightSpec is serialized with deny_unknown_fields.
type WorkerSuspendPreflightSpec struct {
	SessionID    string                `json:"session_id"`
	Repositories []WorkerPreflightRepo `json:"repositories"`
	DryRun       bool                  `json:"dry_run"`
	MoveKeep     *MoveKeepSpec         `json:"move_keep,omitempty"`
	// InspectRawMove asks for the inspection a Move of a raw checkout reads
	// before it asks the person to confirm (RawMoveInspection).
	InspectRawMove bool `json:"inspect_raw_move,omitempty"`
}

func (s WorkerSuspendPreflightSpec) MarshalJSON() ([]byte, error) {
	type plain WorkerSuspendPreflightSpec
	s.Repositories = workerLaunchNonNilSlice(s.Repositories)
	return json.Marshal(plain(s))
}

func (s *WorkerSuspendPreflightSpec) UnmarshalJSON(data []byte) error {
	type plain WorkerSuspendPreflightSpec
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "session_id", "repositories"); err != nil {
		return err
	}
	*s = WorkerSuspendPreflightSpec(decoded)
	return nil
}

// KeepSizeGaps says which keep sizes a dry run reports are a minimum, because
// part of `.mj/keep/` could not be read. SuspendPreflight carries it for a Move
// too: an older client refuses a new field in DryRunEstimate or
// MovePreparation, and a third element in a SkipKeepSize.
type KeepSizeGaps struct {
	KeepDirBytesIncomplete  bool     `json:"keep_dir_bytes_incomplete,omitempty"`
	IncompleteSkipKeepPaths []string `json:"incomplete_skip_keep_paths,omitempty"`
}

// WorkerSuspendPreflightResult is serialized with deny_unknown_fields.
type WorkerSuspendPreflightResult struct {
	// Every requested repository is present. A null value means no origin.
	AcceptedOrigins    map[string]*string      `json:"accepted_origins"`
	Untracked          []UntrackedPath         `json:"untracked"`
	NestedRepositories []UntrackedPath         `json:"nested_repositories"`
	UntrackedStashes   []SuspendUntrackedStash `json:"untracked_stashes"`
	KeepDirs           []KeepDir               `json:"keep_dirs"`
	KeepDirBytes       uint64                  `json:"keep_dir_bytes,omitempty"`
	SkipKeepSizes      []SkipKeepSize          `json:"skip_keep_sizes,omitempty"`
	KeepSizeGaps
	Operations []GitOperation   `json:"operations"`
	Raw        bool             `json:"raw"`
	Blockers   []SuspendBlocker `json:"blockers"`
	DryRun     *DryRunEstimate  `json:"dry_run,omitempty"`
	// RawMove is set only when the spec asked for it (InspectRawMove).
	RawMove *RawMoveInspection `json:"raw_move,omitempty"`
}

// RawMoveInspection is what the worker that holds a raw checkout reads for the
// preview of moving it into an isolated workspace. It travels only between a
// worker and its daemon. It holds no URL and no Git diagnostic: the daemon
// words the preview and any refusal itself.
//
// A checkout that a Move cannot take, because it is a subdirectory of its
// checkout's top level (Subdirectory) or holds submodules with uncommitted
// changes (DirtySubmodules), is reported with only that fact set; the counts
// are not read for a Move that will be refused.
type RawMoveInspection struct {
	// A worker reports an empty default branch if the checkout cannot move
	// or the remote did not advertise a usable HEAD.
	DefaultBranch string `json:"default_branch,omitempty"`
	// Branch is nil for a detached HEAD.
	Branch          *string  `json:"branch"`
	StagedFiles     uint64   `json:"staged_files"`
	UnstagedFiles   uint64   `json:"unstaged_files"`
	UntrackedFiles  uint64   `json:"untracked_files"`
	UntrackedBytes  uint64   `json:"untracked_bytes"`
	UnpushedCommits uint64   `json:"unpushed_commits"`
	DirtySubmodules []string `json:"dirty_submodules"`
	Subdirectory    bool     `json:"subdirectory"`
}

func (i RawMoveInspection) MarshalJSON() ([]byte, error) {
	type plain RawMoveInspection
	i.DirtySubmodules = workerLaunchNonNilSlice(i.DirtySubmodules)
	return json.Marshal(plain(i))
}

func (r WorkerSuspendPreflightResult) MarshalJSON() ([]byte, error) {
	type plain WorkerSuspendPreflightResult
	r.Untracked = workerLaunchNonNilSlice(r.Untracked)
	r.NestedRepositories = workerLaunchNonNilSlice(r.NestedRepositories)
	r.UntrackedStashes = workerLaunchNonNilSlice(r.UntrackedStashes)
	r.KeepDirs = workerLaunchNonNilSlice(r.KeepDirs)
	r.Operations = workerLaunchNonNilSlice(r.Operations)
	r.Blockers = workerLaunchNonNilSlice(r.Blockers)
	return json.Marshal(plain(r))
}

func (r *WorkerSuspendPreflightResult) UnmarshalJSON(data []byte) error {
	type plain WorkerSuspendPreflightResult
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "accepted_origins"); err != nil {
		return err
	}
	*r = WorkerSuspendPreflightResult(decoded)
	return nil
}

// SuspendPreflight is what a suspend or Move would lose, for the person to
// confirm.
type SuspendPreflight struct {
	// AcceptedOrigins is never serialized.
	AcceptedOrigins    map[string]AcceptedOrigin `json:"-"`
	SessionID          string                    `json:"session_id"`
	Untracked          []UntrackedPath           `json:"untracked"`
	NestedRepositories []UntrackedPath           `json:"nested_repositories"`
	UntrackedStashes   []SuspendUntrackedStash   `json:"untracked_stashes"`
	KeepDirs           []KeepDir                 `json:"keep_dirs"`
	KeepDirBytes       uint64                    `json:"keep_dir_bytes,omitempty"`
	KeepSizeGaps
	Operations              []GitOperation             `json:"operations"`
	Raw                     bool                       `json:"raw"`
	Interrupting            bool                       `json:"interrupting"`
	ChildrenNotHandedBack   []string                   `json:"children_not_handed_back"`
	OwningChildrenToSuspend uint64                     `json:"owning_children_to_suspend,omitempty"`
	Blockers                []SuspendBlocker           `json:"blockers"`
	ExistingCheckpoint      *ExistingCheckpointSummary `json:"existing_checkpoint,omitempty"`
	DryRun                  *DryRunEstimate            `json:"dry_run,omitempty"`
}

func (p SuspendPreflight) MarshalJSON() ([]byte, error) {
	type plain SuspendPreflight
	p.Untracked = workerLaunchNonNilSlice(p.Untracked)
	p.NestedRepositories = workerLaunchNonNilSlice(p.NestedRepositories)
	p.UntrackedStashes = workerLaunchNonNilSlice(p.UntrackedStashes)
	p.KeepDirs = workerLaunchNonNilSlice(p.KeepDirs)
	p.Operations = workerLaunchNonNilSlice(p.Operations)
	p.ChildrenNotHandedBack = workerLaunchNonNilSlice(p.ChildrenNotHandedBack)
	p.Blockers = workerLaunchNonNilSlice(p.Blockers)
	return json.Marshal(plain(p))
}

// UnmarshalJSON ignores fields it does not know. Older builds stored this
// answer in an accepted Move, with fields that no longer exist.
func (p *SuspendPreflight) UnmarshalJSON(data []byte) error {
	type plain SuspendPreflight
	if err := agentRequireFields(data, "session_id"); err != nil {
		return err
	}
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*p = SuspendPreflight(decoded)
	return nil
}

// OwningChildrenSuspendWarning is in English: the API carries it.
func OwningChildrenSuspendWarning(count uint64) (string, bool) {
	return owningChildrenSuspendWarning(count, l10n.For(l10n.English))
}

// DisplayOwningChildrenSuspendWarning is OwningChildrenSuspendWarning in the
// interface's language, for the terminal.
func DisplayOwningChildrenSuspendWarning(count uint64) (string, bool) {
	return owningChildrenSuspendWarning(count, l10n.Current())
}

func owningChildrenSuspendWarning(count uint64, l l10n.Localizer) (string, bool) {
	switch count {
	case 0:
		return "", false
	case 1:
		return l.T("Suspending also suspends one child with its own environment and drops that child's untracked files."), true
	}
	return l.F("Suspending also suspends %d children with their own environments and drops their untracked files.", count), true
}

func (p *SuspendPreflight) HasBlockers() bool { return len(p.Blockers) > 0 }

func (p *SuspendPreflight) UntrackedCount() int {
	return len(p.Untracked) + len(p.NestedRepositories) + len(p.UntrackedStashes) + len(p.KeepDirs)
}

// UntrackedDiscardCount is how many untracked items the suspend would
// discard.
func (p *SuspendPreflight) UntrackedDiscardCount() int {
	// Raw preflight describes a single retained checkout.
	if p.Raw {
		return 0
	}
	return p.UntrackedCount()
}

// OperationsToAbort lists operations that need consent because suspend or Move
// saves tracked changes without keeping the operations. Raw checkouts retain
// their operations in place and need no consent.
func (p *SuspendPreflight) OperationsToAbort() []GitOperation {
	if p.Raw {
		return nil
	}
	return p.Operations
}

// GitOperationNames lists the operations with their checkout labels.
func GitOperationNames(operations []GitOperation) string {
	names := make([]string, 0, len(operations))
	for _, operation := range operations {
		names = append(names, operation.DisplayName())
	}
	return strings.Join(names, ", ")
}

// DisplayOperationsToAbort describes the operations a managed checkout will lose.
func DisplayOperationsToAbort(operations []GitOperation) string {
	return l10n.F("In-progress Git operation (%s) will not be kept. Uncommitted changes to tracked files are saved, with conflicts as ordinary edits.", GitOperationNames(operations))
}

// DisplayOperationsLeftBehind names the Git operations that stay in a raw
// checkout. The snapshot saves tracked changes without the operations.
func (p *SuspendPreflight) DisplayOperationsLeftBehind() (string, bool) {
	if !p.Raw || len(p.Operations) == 0 {
		return "", false
	}
	return l10n.F("In-progress Git operation (%s) stays in the raw checkout and does not travel with the session.", GitOperationNames(p.Operations)), true
}

func (p *SuspendPreflight) HasWarnings() bool {
	return p.UntrackedDiscardCount() > 0 ||
		len(p.OperationsToAbort()) > 0 ||
		p.Interrupting ||
		len(p.ChildrenNotHandedBack) > 0 ||
		p.OwningChildrenToSuspend > 0
}

func (p *SuspendPreflight) RequiresConfirmation() bool {
	return p.HasBlockers() || p.HasWarnings() || p.Raw
}

func (p *SuspendPreflight) UntrackedItems() []UntrackedItem {
	count := p.UntrackedDiscardCount()
	if count == 0 {
		return nil
	}
	items := make([]UntrackedItem, 0, count)
	for _, entry := range p.Untracked {
		items = append(items, UntrackedItem{Kind: UntrackedItemPath, Checkout: entry.Checkout, Path: entry.Path})
	}
	for _, entry := range p.NestedRepositories {
		items = append(items, UntrackedItem{Kind: UntrackedItemNestedRepository, Checkout: entry.Checkout, Path: entry.Path})
	}
	for _, entry := range p.UntrackedStashes {
		items = append(items, UntrackedItem{Kind: UntrackedItemStash, Checkout: entry.Checkout, Commit: entry.Commit, Message: entry.Message})
	}
	for _, entry := range p.KeepDirs {
		items = append(items, UntrackedItem{Kind: UntrackedItemKeepDir, Checkout: entry.Checkout})
	}
	return items
}

func (p *SuspendPreflight) ShownConsent() SuspendConsent {
	return SuspendConsent{
		DiscardUntracked: p.UntrackedDiscardCount() > 0,
		AbortOperations:  len(p.OperationsToAbort()) > 0,
	}
}

// suspendShortCommit is the first eight bytes of commit, as Rust's
// `&commit[..commit.len().min(8)]`.
func suspendShortCommit(commit string) string {
	return commit[:min(len(commit), 8)]
}

// UntrackedDisplayPaths is the list of untracked items for UIs and CLI output.
func (p *SuspendPreflight) UntrackedDisplayPaths() []string {
	loc := l10n.Current()
	paths := make([]string, 0, p.UntrackedCount())
	for name := range p.untrackedNames {
		paths = append(paths, name.In(loc))
	}
	return paths
}

// untrackedNames lets a refusal stop after the sample without formatting every
// path. Keep directory contents are reported separately from Git's inventory.
func (p *SuspendPreflight) untrackedNames(yield func(l10n.Message) bool) {
	for _, entry := range p.Untracked {
		if !yield(l10n.Msg("%s", entry.Checkout.ScopedPath(entry.Path))) {
			return
		}
	}
	for _, entry := range p.NestedRepositories {
		if !yield(l10n.Msg("%s (nested repository)", entry.Checkout.ScopedPath(entry.Path))) {
			return
		}
	}
	for _, entry := range p.UntrackedStashes {
		if !yield(entry.displayName()) {
			return
		}
	}
}

func (s SuspendUntrackedStash) displayName() l10n.Message {
	return l10n.Msg("%sstash %s (%s)", s.Checkout.DisplayLabel(""), suspendShortCommit(s.Commit), VisibleText(s.Message))
}

// FormatDroppedUntracked reports a sample of what the final checkpoint
// inventory discarded.
func FormatDroppedUntracked(items []UntrackedItem) string {
	// A summary samples paths; its count covers the entire inventory.
	var sample []string
	for _, item := range items[:min(len(items), 5)] {
		switch item.Kind {
		case UntrackedItemPath, UntrackedItemNestedRepository:
			sample = append(sample, item.Checkout.ScopedPath(item.Path))
		case UntrackedItemKeepDir:
			sample = append(sample, item.Checkout.ScopedPath(".mj/keep/"))
		case UntrackedItemStash:
			sample = append(sample, item.Checkout.DisplayLabel("stash "+suspendShortCommit(item.Commit)))
		}
	}
	return fmt.Sprintf("%d (%s)", len(items), strings.Join(sample, ", "))
}

func (p *SuspendPreflight) untrackedRefusalPreview() (int, any) {
	return p.untrackedPreview(nil)
}

// untrackedPreview includes one .mj/keep/ entry per checkout, without
// exposing the names inside it. The count covers the entire list.
func (p *SuspendPreflight) untrackedPreview(stash *SuspendUntrackedStash) (int, any) {
	const limit = 5
	sample := make([]any, 0, limit)
	for name := range p.untrackedNames {
		sample = append(sample, name)
		if len(sample) == limit {
			break
		}
	}
	// Stashes follow all paths. A repair-only stop needs to identify one
	// even when the paths alone fill the preview.
	if stash != nil && len(p.Untracked)+len(p.NestedRepositories) >= limit {
		sample[limit-1] = stash.displayName()
	}
	seen := make(map[CheckoutKey]bool)
	for _, dir := range p.KeepDirs {
		if seen[dir.Checkout] {
			continue
		}
		seen[dir.Checkout] = true
		if len(sample) < limit {
			sample = append(sample, dir.Checkout.ScopedPath(".mj/keep/"))
		}
	}
	count := p.UntrackedCount() - len(p.KeepDirs) + len(seen)
	preview := joinReplyParts(sample, func(left, right any) l10n.Message { return l10n.Msg("%s, %s", left, right) })
	if count > len(sample) {
		preview = l10n.Msg("%s…", preview)
	}
	return count, preview
}

func (p *SuspendPreflight) MoveUntrackedRefusal() l10n.Message {
	count, preview := p.untrackedRefusalPreview()
	return l10n.CountMsg(count,
		"%d untracked file will not be kept: %s `git add` (or commit) anything you want to keep, or pass `--discard-untracked`.",
		"%d untracked files will not be kept: %s `git add` (or commit) anything you want to keep, or pass `--discard-untracked`.",
		count, preview)
}

func (p *SuspendPreflight) SuspendUntrackedRefusal() l10n.Message {
	count, preview := p.untrackedRefusalPreview()
	return l10n.CountMsg(count,
		"%d untracked file will not be kept: %s `git add` (or commit) anything you want to keep, or pass `--discard-untracked`. Ignored files are never kept.",
		"%d untracked files will not be kept: %s `git add` (or commit) anything you want to keep, or pass `--discard-untracked`. Ignored files are never kept.",
		count, preview)
}

// StopUntrackedRefusal is for callers that cannot grant discard consent.
func (p *SuspendPreflight) StopUntrackedRefusal() l10n.Message {
	if len(p.UntrackedStashes) > 0 {
		count, preview := p.untrackedPreview(&p.UntrackedStashes[0])
		return l10n.CountMsg(count,
			"%d untracked item will not be kept: %s\nCommit files you want to keep or move them outside the workspace. Save the contents of any Git stashes with untracked files, then drop those stashes. Remove the remaining untracked items and try again.",
			"%d untracked items will not be kept: %s\nCommit files you want to keep or move them outside the workspace. Save the contents of any Git stashes with untracked files, then drop those stashes. Remove the remaining untracked items and try again.",
			count, preview)
	}
	count, preview := p.untrackedRefusalPreview()
	return l10n.CountMsg(count,
		"%d untracked item will not be kept: %s\nCommit files you want to keep or move them outside the workspace. Save any other work you need, then remove the remaining untracked items and try again.",
		"%d untracked items will not be kept: %s\nCommit files you want to keep or move them outside the workspace. Save any other work you need, then remove the remaining untracked items and try again.",
		count, preview)
}

// WorkerResolveBlockersSpec is the repositories `hel worker
// resolve-suspend-blockers` repairs.
type WorkerResolveBlockersSpec struct {
	Repositories []WorkerPreflightRepo `json:"repositories"`
}

func (s *WorkerResolveBlockersSpec) UnmarshalJSON(data []byte) error {
	type plain WorkerResolveBlockersSpec
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "repositories"); err != nil {
		return err
	}
	*s = WorkerResolveBlockersSpec(decoded)
	return nil
}

// MovedWorktreeSummary is one external worktree moved inside its clone.
type MovedWorktreeSummary struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func (s *MovedWorktreeSummary) UnmarshalJSON(data []byte) error {
	type plain MovedWorktreeSummary
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "from", "to"); err != nil {
		return err
	}
	*s = MovedWorktreeSummary(decoded)
	return nil
}

// WorkerResolveBlockersResult is what the worker's safe remediation did.
type WorkerResolveBlockersResult struct {
	ClearedHiddenPaths []string               `json:"cleared_hidden_paths"`
	MovedWorktrees     []MovedWorktreeSummary `json:"moved_worktrees"`
	SkippedWorktrees   []string               `json:"skipped_worktrees"`
}

func (r WorkerResolveBlockersResult) MarshalJSON() ([]byte, error) {
	type plain WorkerResolveBlockersResult
	return json.Marshal(SerdeCollections(plain(r)))
}

func (r *WorkerResolveBlockersResult) UnmarshalJSON(data []byte) error {
	type plain WorkerResolveBlockersResult
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "cleared_hidden_paths", "moved_worktrees", "skipped_worktrees"); err != nil {
		return err
	}
	*r = WorkerResolveBlockersResult(decoded)
	return nil
}

// ResolveSuspendBlockersResponse is the daemon's answer to a safe blocker
// remediation: what changed, and the preflight after it.
type ResolveSuspendBlockersResponse struct {
	ClearedHiddenPaths []string               `json:"cleared_hidden_paths"`
	MovedWorktrees     []MovedWorktreeSummary `json:"moved_worktrees"`
	SkippedWorktrees   []string               `json:"skipped_worktrees"`
	Preflight          SuspendPreflight       `json:"preflight"`
}

func (r ResolveSuspendBlockersResponse) MarshalJSON() ([]byte, error) {
	type plain ResolveSuspendBlockersResponse
	return json.Marshal(SerdeCollections(plain(r)))
}

func (r *ResolveSuspendBlockersResponse) UnmarshalJSON(data []byte) error {
	type plain ResolveSuspendBlockersResponse
	var decoded plain
	if err := workerLaunchDecodeStrict(data, &decoded, "cleared_hidden_paths", "moved_worktrees", "skipped_worktrees", "preflight"); err != nil {
		return err
	}
	*r = ResolveSuspendBlockersResponse(decoded)
	return nil
}

// Summary is the one-line report of a remediation.
func (r *ResolveSuspendBlockersResponse) Summary() string {
	text := fmt.Sprintf("Cleared flags on %d paths; moved %d worktrees; skipped %d worktrees.",
		len(r.ClearedHiddenPaths), len(r.MovedWorktrees), len(r.SkippedWorktrees))
	if len(r.MovedWorktrees) > 0 {
		moves := make([]string, len(r.MovedWorktrees))
		for i, moved := range r.MovedWorktrees {
			moves[i] = moved.From + " -> " + moved.To
		}
		text += " Moved: " + strings.Join(moves, ", ") + "."
	}
	if len(r.SkippedWorktrees) > 0 {
		text += " Skipped: " + strings.Join(r.SkippedWorktrees, "; ") + "."
	}
	return text
}
